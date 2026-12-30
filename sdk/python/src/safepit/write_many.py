"""What ``files.write_many`` sends, and what it knows about each file afterwards.

Small files share a request, as a tar. Larger ones, and all of them on a server
that doesn't take archives, have one each, like ``files.write``. The requests
themselves are made by Files and AsyncFiles.
"""

from __future__ import annotations

import re
from typing import Collection, Dict, Iterable, Iterator, List, NamedTuple, Optional, Tuple, TypedDict, Union, cast

from .errors import ApiError, FileFailure, SafepitError, WriteManyError

FileData = Union[bytes, bytearray, memoryview, str]

#: How many requests are under way at once. httpx opens a new connection for
#: nearly each one when there are more than 20.
MAX_REQUESTS = 16
#: How much of the files is in memory, and on its way, at once: a slow line has
#: to get it through within the timeout. A larger file goes alone.
MAX_BYTES = 16 << 20
#: The most that one tar has. A new connection begins slowly, so several small
#: ones side by side are there before a large one. And a server that doesn't take
#: them may close the connection on a body that is over 256 KiB.
PACK_BYTES = 64 << 10
#: Larger files go alone.
PACK_FILE_BYTES = 32 << 10
MAX_PACK_NAME = 4096

_BLOCK = 512
_END = bytes(2 * _BLOCK)
_OCTAL_RE = re.compile("[0-7]{1,8}")


class _FileWrite(TypedDict):
    path: str
    data: FileData


class FileWrite(_FileWrite, total=False):
    """A file for ``files.write_many``: ``{"path": "run.sh", "data": "...", "mode": 0o755}``."""

    #: Octal permission bits, such as ``0o755`` or ``"0755"``. Without them an
    #: existing file keeps its own, and a new one gets 0644.
    mode: Optional[Union[str, int]]


def utf8(text: str) -> bytes:
    """Bytes of text; half of a surrogate pair is refused, not changed on the way."""
    try:
        return text.encode("utf-8")
    except UnicodeEncodeError:
        raise SafepitError("the request holds text that is not valid Unicode") from None


def write_params(path: str, mode: Optional[Union[str, int]]) -> Dict[str, str]:
    params = {"path": path}
    if mode is not None:
        params["mode"] = format(mode, "o") if isinstance(mode, int) else mode
    return params


def _octal(value: int, digits: int) -> bytes:
    return b"%0*o\0" % (digits, value)


def _header(name: bytes, mode: int, size: int, kind: bytes) -> bytes:
    head = b"".join(
        (
            name.ljust(100, b"\0"),
            _octal(mode, 7),
            _octal(0, 7),
            _octal(0, 7),
            _octal(size, 11),
            _octal(0, 11),
            b" " * 8,  # the checksum counts as blanks
            kind,
            bytes(100),
            b"ustar\x0000",
        )
    ).ljust(_BLOCK, b"\0")
    return head[:148] + b"%06o\0 " % sum(head) + head[156:]


def _padding(size: int) -> bytes:
    return bytes(-size % _BLOCK)


def _pax_path(name: bytes) -> bytes:
    rest = b" path=" + name + b"\n"
    size = len(rest) + 1
    while len(b"%d" % size) + len(rest) != size:
        size = len(b"%d" % size) + len(rest)
    return b"%d" % size + rest


def tar_head(name: bytes, mode: int, size: int) -> bytes:
    """What a tar has before the content of a regular file."""
    if len(name) <= 100 and name.isascii():
        return _header(name, mode, size, b"0")
    record = _pax_path(name)
    return (
        _header(b"PaxHeader", 0o644, len(record), b"x")
        + record
        + _padding(len(record))
        + _header(b"file", mode, size, b"0")
    )


def _pack_mode(mode: Optional[Union[str, int]]) -> Optional[int]:
    """The mode of a file in a tar, where 0 stands for none; None when only a request of its own can say it."""
    if mode is None:
        return 0
    text = write_params("", mode)["mode"]
    value = int(text, 8) if _OCTAL_RE.fullmatch(text) else 0
    return value if 0 < value <= 0o777 else None


def _same_path(path: str) -> str:
    """path without what doesn't change it: only "a//b" and "./a", as ".." may cross a link."""
    parts = "/".join(part for part in path.split("/") if part not in ("", "."))
    return ("/" if path.startswith("/") else "") + parts


class _File(NamedTuple):
    path: str
    data: FileData
    params: Dict[str, str]
    size: int
    #: What a tar has before the content; None when it goes alone.
    head: Optional[bytes]


class Job(NamedTuple):
    """One request: a file, or a tar of several."""

    files: List[int]
    pack: bool
    size: int


class ManyFiles:
    """The files of one call."""

    def __init__(self, files: Iterable[FileWrite], archives: bool) -> None:
        self._archives = archives
        self._packs = 0  # how many tars the server took
        #: Nothing more is sent.
        self.stopped = False
        #: How many requests ended well: with a rate limit, whether waiting helps.
        self.progress = 0
        #: Files of a tar that was refused, to go alone.
        self.again: List[int] = []
        self.first_error: Optional[SafepitError] = None
        self._first_path = ""
        self._files: List[_File] = []
        self._written: List[bool] = []
        self._sent: List[bool] = []
        self._packed: List[bool] = []
        self._failed: Dict[int, SafepitError] = {}
        self._unknown: Dict[int, SafepitError] = {}
        seen: Dict[str, str] = {}
        for file in files:
            entry = self._read(file)
            same = _same_path(entry.path)
            if same in seen:
                raise SafepitError(f"two files have the same path: {seen[same][:256]!r} and {entry.path[:256]!r}")
            seen[same] = entry.path
            self._files.append(entry)
        self._written = [False] * len(self._files)
        self._sent = [False] * len(self._files)
        self._packed = [False] * len(self._files)

    @staticmethod
    def _read(file: FileWrite) -> _File:
        # Not everybody has a type checker, and bytes(5) are five zeros.
        if not isinstance(cast(object, file), dict) or not isinstance(cast(object, file.get("path")), str):
            raise SafepitError('write_many takes a list of {"path": ..., "data": ...}')
        path, data, mode = file["path"], file.get("data"), file.get("mode")
        if not isinstance(data, (bytes, bytearray, memoryview, str)):
            raise SafepitError(f"{path[:256]!r}: data has to be bytes or a string")
        if mode is not None and not isinstance(cast(object, mode), (str, int)):
            raise SafepitError(f"{path[:256]!r}: mode has to be a number or a string")
        name = utf8(path)
        if isinstance(data, str):
            size = len(utf8(data))
        else:
            size = data.nbytes if isinstance(data, memoryview) else len(data)
        params = write_params(path, mode)
        utf8(params.get("mode", ""))
        tar_mode = _pack_mode(mode)
        head = None
        if (
            tar_mode is not None
            and size <= PACK_FILE_BYTES
            and 0 < len(name) <= MAX_PACK_NAME
            and b"\0" not in name
            and not name.endswith(b"/")
        ):
            head = tar_head(name, tar_mode, size)
        return _File(path, data, params, size, head)

    def __len__(self) -> int:
        return len(self._files)

    def jobs(self) -> Iterator[Job]:
        """All files."""
        pack: List[int] = []
        size = 0
        for index, file in enumerate(self._files):
            if file.head is None or not self._archives:
                yield Job([index], False, file.size)
                continue
            cost = len(file.head) + file.size + -file.size % _BLOCK
            if pack and size + cost + len(_END) > PACK_BYTES:
                yield from self._job(pack, size)
                pack, size = [], 0
            pack.append(index)
            size += cost
        if pack:
            yield from self._job(pack, size)

    def _job(self, pack: List[int], size: int) -> Iterator[Job]:
        if len(pack) == 1 or not self._archives:
            for index in pack:
                yield Job([index], False, self._files[index].size)
        else:
            yield Job(pack, True, size + len(_END))

    def jobs_again(self) -> Iterator[Job]:
        for index in self.again:
            yield Job([index], False, self._files[index].size)

    def full(self, running: Collection[Job], job: Job) -> bool:
        """Whether job has to wait for one of those that are under way."""
        size = job.size + sum(other.size for other in running)
        return len(running) > 0 and not self.stopped and (len(running) >= MAX_REQUESTS or size > MAX_BYTES)

    def start(self, job: Job) -> Optional[Tuple[Dict[str, str], bytes]]:
        """The query and the body of a job, which is sent now; None when it isn't."""
        if self.stopped:
            return None
        for index in job.files:
            self._sent[index] = True
        try:
            if not job.pack:
                file = self._files[job.files[0]]
                return file.params, self._content(file)
            parts: List[bytes] = []
            for index in job.files:
                self._packed[index] = True
                file = self._files[index]
                parts += (cast(bytes, file.head), self._content(file), _padding(file.size))
            parts.append(_END)
            return {}, b"".join(parts)
        except SafepitError as exc:
            self.ended(job, exc)
            return None

    @staticmethod
    def _content(file: _File) -> bytes:
        content = utf8(file.data) if isinstance(file.data, str) else bytes(file.data)
        if len(content) != file.size:
            raise SafepitError(f"{file.path[:256]!r} changed while it was sent")
        return content

    def ended(self, job: Job, error: Optional[SafepitError]) -> None:
        """What the answer to a job says about its files."""
        if error is None:
            self.progress += 1
            if job.pack:
                self._packs += 1
            for index in job.files:
                self._written[index] = True
                self._unknown.pop(index, None)
            return
        status = error.status if isinstance(error, ApiError) else 0
        if job.pack and status in (400, 403, 404, 405, 413, 500, 501):
            # Which file it was, and what about the others: that they say alone.
            if status in (404, 405) and self._packs == 0:
                self._archives = False
            self.again += job.files
            self._unknown.update(dict.fromkeys(job.files, error))
            return
        if self.first_error is None:
            self.first_error, self._first_path = error, self._files[job.files[0]].path
        for index in job.files:
            # A 500 is the sandbox's own, such as a full disk: the file is as it
            # was, unless a tar had it before.
            refused = 400 <= status < 500 or (status == 500 and not self._packed[index])
            self._unknown.pop(index, None)
            (self._failed if refused else self._unknown)[index] = error
        # These are about the file, and the next one may be fine.
        if status not in (400, 403, 413, 414) or cast(ApiError, error).code == "owner_suspended":
            self.stopped = True

    def goes_on(self, progress: int) -> bool:
        """Whether a request that the rate limit refused, after all of its retries, is worth another wait.

        Side by side the files use up in a second what one after the other had
        minutes for, so it is as long as any of them gets through.
        """
        return self.progress > progress and not self.stopped

    def no_archives(self) -> bool:
        """Whether that 404 was about the archive, and not about the sandbox or a file."""
        missing = any(isinstance(error, ApiError) and error.status == 404 for error in self._failed.values())
        return not self._archives and self._packs == 0 and any(self._written) and not missing

    def check(self) -> None:
        """Raises WriteManyError unless every file is written."""
        if all(self._written):
            return
        first = cast(SafepitError, self.first_error)
        if isinstance(first, ApiError) and first.status == 404:
            # The sandbox is gone, which is also why its tars were refused.
            for index in [i for i, error in self._unknown.items() if str(error) == str(first)]:
                self._failed[index] = self._unknown.pop(index)

        def failures(errors: Dict[int, SafepitError]) -> List[FileFailure]:
            return [FileFailure(self._files[index].path, errors[index]) for index in sorted(errors)]

        def paths(which: List[bool]) -> List[str]:
            return [file.path for file, there in zip(self._files, which) if there]

        raise WriteManyError(
            self._first_path,
            first,
            written=paths(self._written),
            failed=failures(self._failed),
            unknown=failures(self._unknown),
            not_sent=paths([not sent for sent in self._sent]),
        ) from first
