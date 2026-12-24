"""The decisions of a release on GitHub (.github/workflows/release.yml).

  release.py tag TAG           what a tag means, as lines name=value; the tags
                               already in the repository decide if it is the latest
  release.py packages DIR V    fails unless DIR has the three packages of version V,
                               with the right names, versions and files
  release.py npm DIR V         new | same: is this version on npm already?
  release.py pypi DIR V        the same for PyPI
  release.py image REF V REV   the same for an image, built from commit REV
  release.py unreleased TAG    fails if the release of TAG on GitHub is public already
  release.py draft DIR TAG     a draft release with every file of DIR
  release.py publish TAG L     makes the draft public; L is true if it is the latest

A version that is already published is never replaced. With the same content it
is "same", so that a release that failed half way can run again; with other
content the command fails. The last three use gh, with the repository in
GH_REPO. Standard library only, Python 3.9+.
"""

import base64
import email.parser
import hashlib
import io
import json
import re
import subprocess
import sys
import tarfile
import urllib.error
import urllib.request
import zipfile
from pathlib import Path

NPM_NAME = "@safepit/sdk"
PYPI_NAME = "safepit-sdk"
REPOSITORY = "https://github.com/Danutu89/safepit"
NPM_REGISTRY = "https://registry.npmjs.org"
PYPI = "https://pypi.org/pypi"
MAX_DOWNLOAD = 64 << 20

NUMBER = r"(0|[1-9][0-9]*)"
TAG = re.compile(rf"v{NUMBER}\.{NUMBER}\.{NUMBER}(?:-rc([1-9][0-9]*))?")


class ReleaseError(Exception):
    pass


# --- versions -------------------------------------------------------------


def parse_tag(tag):
    """(major, minor, patch, rc), with rc None for a final version."""
    match = TAG.fullmatch(tag)
    if match is None:
        raise ReleaseError("the tag must look like v1.2.3 or v1.2.3-rc1")
    return tuple(None if part is None else int(part) for part in match.groups())


def python_version(version):
    """The same version as PEP 440 writes it: 0.2.0-rc1 is 0.2.0rc1."""
    parse_tag("v" + version)
    return version.replace("-rc", "rc")


def describe(tag, tags):
    """What to call this release everywhere, given all the tags there are."""
    major, minor, patch, rc = parse_tag(tag)
    finals = []
    for other in tags:
        try:
            parsed = parse_tag(other)
        except ReleaseError:
            continue
        if parsed[3] is None:
            finals.append(parsed[:3])
    this = (major, minor, patch)
    final = rc is None
    latest = final and all(this >= other for other in finals)
    newest_of_line = final and all(this >= other for other in finals if other[:2] == this[:2])
    image_tags = []
    if newest_of_line:
        image_tags.append(f"{major}.{minor}")
    if latest:
        image_tags.append("latest")
    if not final:
        npm_tag = "next"
    elif latest:
        npm_tag = "latest"
    else:
        # A fix for an older version. npm refuses "0.1", which is a range.
        npm_tag = f"release-{major}.{minor}"
    version = tag[1:]
    return {
        "version": version,
        "python_version": python_version(version),
        "prerelease": str(not final).lower(),
        "latest": str(latest).lower(),
        "image_tags": " ".join(image_tags),
        "npm_tag": npm_tag,
    }


# --- packages -------------------------------------------------------------


def package_paths(directory, version):
    python = python_version(version)
    base = Path(directory)
    return {
        "npm": base / f"safepit-sdk-{version}.tgz",
        "sdist": base / f"safepit_sdk-{python}.tar.gz",
        "wheel": base / f"safepit_sdk-{python}-py3-none-any.whl",
    }


def unpack(data, name):
    """{path: (content, executable)} of a .tgz, .tar.gz or .whl."""
    files = {}
    if name.endswith(".whl"):
        with zipfile.ZipFile(io.BytesIO(data)) as archive:
            for info in archive.infolist():
                if not info.is_dir():
                    files[info.filename] = (archive.read(info), bool(info.external_attr >> 16 & 0o111))
        return files
    with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
        for member in archive:
            if member.isdir():
                continue
            if not member.isfile():
                raise ReleaseError(f"{name} has something that is not a file: {member.name}")
            files[member.name] = (archive.extractfile(member).read(), bool(member.mode & 0o111))
    return files


def expect(what, found, wanted):
    if found != wanted:
        raise ReleaseError(f"{what} is {found!r}, not {wanted!r}")


def check_packages(directory, version):
    paths = package_paths(directory, version)
    found = sorted(p.name for p in Path(directory).iterdir())
    expect(f"the content of {directory}", found, sorted(p.name for p in paths.values()))

    files = unpack(paths["npm"].read_bytes(), paths["npm"].name)
    package = json.loads(files["package/package.json"][0])
    expect("the npm name", package["name"], NPM_NAME)
    expect("the npm version", package["version"], version)
    expect("the npm repository", package["repository"]["url"], f"git+{REPOSITORY}.git")
    expect("publishConfig", package.get("publishConfig"), {"access": "public"})
    expect("private", package.get("private", False), False)
    for path in ("LICENSE", "README.md", "dist/index.js", "dist/index.d.ts", "src/index.ts"):
        if f"package/{path}" not in files:
            raise ReleaseError(f"the npm package has no {path}")
    for path in files:
        if not re.fullmatch(r"package/(package\.json|LICENSE|README\.md|dist/[a-z]+(\.d\.ts|\.js)(\.map)?|src/[a-z]+\.ts)", path):
            raise ReleaseError(f"the npm package should not have {path}")

    python = python_version(version)
    root = f"safepit_sdk-{python}"
    info = f"{root}.dist-info"
    wheel = unpack(paths["wheel"].read_bytes(), paths["wheel"].name)
    sdist = unpack(paths["sdist"].read_bytes(), paths["sdist"].name)
    code = r"safepit/([a-z_]+\.py|py\.typed)"
    for path in ("safepit/__init__.py", "safepit/py.typed", f"{info}/licenses/LICENSE"):
        if path not in wheel:
            raise ReleaseError(f"the wheel has no {path}")
    for path in wheel:
        if not re.fullmatch(rf"{code}|{re.escape(info)}/(METADATA|WHEEL|RECORD|licenses/LICENSE)", path):
            raise ReleaseError(f"the wheel should not have {path}")
    for path in (f"{root}/pyproject.toml", f"{root}/README.md", f"{root}/LICENSE", f"{root}/src/safepit/__init__.py"):
        if path not in sdist:
            raise ReleaseError(f"the sdist has no {path}")
    for path in sdist:
        if not re.fullmatch(rf"{re.escape(root)}/(PKG-INFO|\.gitignore|pyproject\.toml|README\.md|LICENSE|src/{code})", path):
            raise ReleaseError(f"the sdist should not have {path}")
    for name, content in (("wheel", wheel[f"{info}/METADATA"][0]), ("sdist", sdist[f"{root}/PKG-INFO"][0])):
        metadata = email.parser.Parser().parsestr(content.decode())
        expect(f"the name in the {name}", metadata["Name"], PYPI_NAME)
        expect(f"the version in the {name}", metadata["Version"], python)
        expect(f"the license in the {name}", metadata["License-Expression"], "Apache-2.0")
        if any(value.startswith("Private ::") for value in metadata.get_all("Classifier", [])):
            raise ReleaseError(f"the {name} is still marked as private")


# --- what is published already --------------------------------------------


def http_get(url):
    """The body, or None for 404."""
    request = urllib.request.Request(url, headers={"User-Agent": "safepit-release", "Cache-Control": "no-cache"})
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            body = response.read(MAX_DOWNLOAD + 1)
    except urllib.error.HTTPError as error:
        if error.code == 404:
            return None
        raise ReleaseError(f"{url} answered {error.code}") from None
    except OSError as error:
        raise ReleaseError(f"{url}: {error}") from None
    if len(body) > MAX_DOWNLOAD:
        raise ReleaseError(f"{url} is too large")
    return body


def compare(path, published, where):
    """Same files with the same content; the compression may be different."""
    ours = unpack(path.read_bytes(), path.name)
    theirs = unpack(published, path.name)
    if ours == theirs:
        return
    changed = sorted(p for p in ours.keys() | theirs.keys() if ours.get(p) != theirs.get(p))
    raise ReleaseError(
        f"{path.name} is on {where} already, with other content ({', '.join(changed[:5])}); "
        "a published version cannot be replaced: release another one"
    )


def npm_state(directory, version, get=http_get):
    path = package_paths(directory, version)["npm"]
    body = get(f"{NPM_REGISTRY}/{NPM_NAME.replace('/', '%2f')}")
    if body is None:
        raise ReleaseError(
            f"{NPM_NAME} is not on npm. The first version is published by hand, because a trusted "
            "publisher can only be set for a package that exists: see docs/DEVELOPMENT.md"
        )
    published = json.loads(body).get("versions", {}).get(version)
    if published is None:
        return "new"
    dist = published["dist"]
    digest = "sha512-" + base64.b64encode(hashlib.sha512(path.read_bytes()).digest()).decode()
    if dist.get("integrity") == digest:
        return "same"
    tarball = get(dist["tarball"])
    if tarball is None:
        raise ReleaseError(f"npm lists {version} but not its file")
    compare(path, tarball, "npm")
    return "same"


def pypi_state(directory, version, get=http_get):
    """A half finished upload is "new": the upload skips the files that are there."""
    paths = package_paths(directory, version)
    body = get(f"{PYPI}/{PYPI_NAME}/{python_version(version)}/json")
    if body is None:
        return "new"
    published = {item["filename"]: item for item in json.loads(body)["urls"]}
    ours = {path.name: path for key, path in paths.items() if key != "npm"}
    extra = sorted(published.keys() - ours.keys())
    if extra:
        raise ReleaseError(f"PyPI has files of {version} that this release does not: {', '.join(extra)}")
    for name, item in published.items():
        if item["digests"]["sha256"] == hashlib.sha256(ours[name].read_bytes()).hexdigest():
            continue
        content = get(item["url"])
        if content is None:
            raise ReleaseError(f"PyPI lists {name} but does not have it")
        compare(ours[name], content, "PyPI")
    return "same" if published.keys() == ours.keys() else "new"


def inspect_image(reference):
    done = subprocess.run(
        ["docker", "buildx", "imagetools", "inspect", reference, "--format", "{{json .Image}}"],
        capture_output=True, text=True, timeout=120, check=False,
    )
    return done.returncode, done.stdout, done.stderr


def image_state(reference, version, revision, inspect=inspect_image):
    code, out, err = inspect(reference)
    if code != 0:
        # A package that does not exist yet is "denied" on ghcr.io. If it does
        # exist and is not ours, the push fails too, so nothing gets replaced.
        if re.search(r"not found|manifest unknown|403 Forbidden|denied", err):
            return "new"
        raise ReleaseError(f"could not look up {reference}: {err.strip()[-300:]}")
    images = json.loads(out)
    if sorted(images) != ["linux/amd64", "linux/arm64"]:
        raise ReleaseError(f"{reference} exists, for {', '.join(sorted(images))} instead of both architectures")
    for platform, image in images.items():
        labels = image.get("config", {}).get("Labels") or {}
        found = (labels.get("org.opencontainers.image.version"), labels.get("org.opencontainers.image.revision"))
        if found != (version, revision):
            raise ReleaseError(
                f"{reference} exists already, {platform} built from {found[1]} as {found[0]}; "
                "a published version cannot be replaced: release another one"
            )
    return "same"


# --- the release on GitHub ------------------------------------------------


def run_gh(*args):
    done = subprocess.run(["gh", *args], capture_output=True, text=True, timeout=1200, check=False)
    if done.returncode != 0:
        raise ReleaseError(f"gh {' '.join(args[:2])}: {done.stderr.strip()[-300:]}")
    return done.stdout


def github_releases(tag, gh):
    """The releases of a tag, drafts too when the token may write."""
    fields = "{id, draft, tag_name, assets: [.assets[] | {name, digest}]}"
    out = gh("api", "--paginate", "repos/{owner}/{repo}/releases?per_page=100", "--jq", f".[] | {fields} | @json")
    return [entry for entry in map(json.loads, out.splitlines()) if entry["tag_name"] == tag]


def require_unreleased(tag, gh=run_gh):
    found = github_releases(tag, gh)
    if any(not entry["draft"] for entry in found):
        raise ReleaseError(f"the release {tag} is public already and is not changed: release another version")
    return found


def draft_release(directory, tag, gh=run_gh):
    files = sorted(Path(directory).iterdir())
    # From an earlier run of this tag that did not get to the end.
    for entry in require_unreleased(tag, gh):
        gh("api", "--method", "DELETE", f"repos/{{owner}}/{{repo}}/releases/{entry['id']}")
    prerelease = [] if parse_tag(tag)[3] is None else ["--prerelease"]
    gh("release", "create", tag, "--draft", "--verify-tag", "--generate-notes", "--title", f"Safepit {tag[1:]}",
       *prerelease, "--", *map(str, files))
    found = require_unreleased(tag, gh)
    if len(found) != 1:
        raise ReleaseError(f"there are {len(found)} drafts of {tag}")
    uploaded = {asset["name"]: asset["digest"] for asset in found[0]["assets"]}
    ours = {file.name: "sha256:" + hashlib.sha256(file.read_bytes()).hexdigest() for file in files}
    if uploaded != ours:
        wrong = sorted(n for n in ours.keys() | uploaded.keys() if ours.get(n) != uploaded.get(n))
        raise ReleaseError(f"the draft does not have the files that were uploaded: {', '.join(wrong)}")


def publish_release(tag, latest, gh=run_gh):
    expect("latest", latest in ("true", "false"), True)
    drafts = require_unreleased(tag, gh)
    if len(drafts) != 1:
        raise ReleaseError(f"there are {len(drafts)} drafts of {tag}, not one")
    gh("api", "--method", "PATCH", f"repos/{{owner}}/{{repo}}/releases/{drafts[0]['id']}",
       "-F", "draft=false", "-f", f"make_latest={latest}")


def main(argv):
    usage = {"tag": 1, "packages": 2, "npm": 2, "pypi": 2, "image": 3, "unreleased": 1, "draft": 2, "publish": 2}
    if not argv or usage.get(argv[0]) != len(argv) - 1:
        print(__doc__, file=sys.stderr)
        return 2
    command, args = argv[0], argv[1:]
    try:
        if command == "tag":
            parse_tag(args[0])
            tags = subprocess.run(["git", "tag", "--list", "v*"], capture_output=True, text=True, check=True).stdout.split()
            if args[0] not in tags:
                raise ReleaseError(f"there is no tag {args[0]} here")
            for key, value in describe(args[0], tags).items():
                print(f"{key}={value}")
        elif command == "packages":
            check_packages(*args)
        elif command in ("unreleased", "draft", "publish"):
            {"unreleased": require_unreleased, "draft": draft_release, "publish": publish_release}[command](*args)
        else:
            print({"npm": npm_state, "pypi": pypi_state, "image": image_state}[command](*args))
    except (ReleaseError, KeyError, ValueError, OSError, subprocess.SubprocessError, tarfile.TarError, zipfile.BadZipFile) as error:
        detail = str(error) if isinstance(error, ReleaseError) else f"{type(error).__name__}: {error}"
        print(f"release: {detail}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
