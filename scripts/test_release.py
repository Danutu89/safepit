"""Tests of release.py: python3 scripts/test_release.py"""

import base64
import hashlib
import io
import json
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import release
from release import ReleaseError


def tgz(files, level=9):
    out = io.BytesIO()
    with tarfile.open(fileobj=out, mode="w:gz", compresslevel=level) as archive:
        for name, content in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(content)
            info.mode = 0o644
            archive.addfile(info, io.BytesIO(content))
    return out.getvalue()


def whl(files):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w") as archive:
        for name, content in files.items():
            archive.writestr(name, content)
    return out.getvalue()


def packages(directory, version="0.2.0-rc1", **changes):
    """The three packages; changes replace what is in them."""
    python = release.python_version(version)
    root, info = f"safepit_sdk-{python}", f"safepit_sdk-{python}.dist-info"
    package = {
        "name": "@safepit/sdk", "version": version, "publishConfig": {"access": "public"},
        "repository": {"url": "git+https://github.com/Danutu89/safepit.git"}, **changes.get("package", {}),
    }
    metadata = changes.get("metadata") or (
        f"Metadata-Version: 2.4\nName: safepit-sdk\nVersion: {python}\nLicense-Expression: Apache-2.0\n"
    )
    npm = {"package.json": json.dumps(package).encode()}
    npm.update({n: b"x" for n in ("LICENSE", "README.md", "dist/index.js", "dist/index.d.ts", "src/index.ts")})
    npm.update(changes.get("npm", {}))
    wheel = {"safepit/__init__.py": b"x", "safepit/py.typed": b"", f"{info}/licenses/LICENSE": b"x",
             f"{info}/METADATA": metadata.encode(), **changes.get("wheel", {})}
    sdist = {f"{root}/{n}": b"x" for n in ("pyproject.toml", "README.md", "LICENSE", "src/safepit/__init__.py")}
    sdist.update({f"{root}/PKG-INFO": metadata.encode(), **changes.get("sdist", {})})
    paths = release.package_paths(directory, version)
    paths["npm"].write_bytes(tgz({f"package/{n}": c for n, c in npm.items() if c is not None}))
    paths["wheel"].write_bytes(whl(wheel))
    paths["sdist"].write_bytes(tgz(sdist))
    return paths


class Case(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dir = Path(temp.name)


class Tags(unittest.TestCase):
    def test_refused(self):
        for tag in ("0.2.0", "v0.2", "v0.2.0.1", "v01.2.0", "v0.2.0-rc", "v0.2.0-rc0", "v0.2.0-rc01", "v0.2.0-beta1",
                    "v0.2.0rc1", "v0.2.0+1", "v0.2.0\n", " v0.2.0", "v0.2.0-rc1;id", "v٠.2.0", "", "v0.2.0-rc1\nlatest=true"):
            with self.subTest(tag), self.assertRaises(ReleaseError):
                release.describe(tag, [tag])

    def check(self, tag, others, **wanted):
        found = release.describe(tag, [tag, *others])
        self.assertEqual(found, {**found, **wanted})

    def test_final(self):
        self.check("v0.2.0", ["v0.1.0", "v0.10.0-rc1", "v9.0.0-rc1", "nonsense", "v9"], version="0.2.0",
                   python_version="0.2.0", prerelease="false", latest="true", npm_tag="latest", image_tags="0.2 latest")

    def test_prerelease_never_moves_a_tag(self):
        self.check("v0.2.0-rc10", ["v0.1.0"], version="0.2.0-rc10", python_version="0.2.0rc10",
                   prerelease="true", latest="false", npm_tag="next", image_tags="")
        self.check("v0.1.0-rc1", [], latest="false", npm_tag="next", image_tags="")

    def test_fix_for_an_old_version(self):
        self.check("v0.9.3", ["v0.9.2", "v0.10.0"], latest="false", npm_tag="release-0.9", image_tags="0.9")

    def test_running_an_old_tag_again(self):
        self.check("v0.9.2", ["v0.9.3", "v0.10.0"], latest="false", npm_tag="release-0.9", image_tags="")

    def test_command(self):
        with tempfile.TemporaryDirectory() as repo:
            git = ["git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"]
            subprocess.run([*git, "init", "-q"], check=True)
            subprocess.run([*git, "commit", "-q", "--allow-empty", "-m", "x"], check=True)
            for tag in ("v0.1.0", "v0.2.0-rc1"):
                subprocess.run([*git, "tag", tag], check=True)

            def run(tag):
                command = [sys.executable, release.__file__, "tag", tag]
                return subprocess.run(command, cwd=repo, capture_output=True, text=True, check=False)

            self.assertEqual(run("v0.1.0").stdout, "version=0.1.0\npython_version=0.1.0\nprerelease=false\nlatest=true\n"
                                                   "image_tags=0.1 latest\nnpm_tag=latest\n")
            for tag, message in (("v0.3.0", "there is no tag v0.3.0"), ("v0.3", "must look like")):
                done = run(tag)
                self.assertEqual((done.returncode, done.stdout), (1, ""))
                self.assertIn(message, done.stderr)


class Packages(Case):
    def test_good(self):
        packages(self.dir)
        release.check_packages(self.dir, "0.2.0-rc1")

    def test_bad(self):
        python = "Metadata-Version: 2.4\nName: safepit-sdk\nVersion: 0.2.0rc1\nLicense-Expression: Apache-2.0\n"
        for what, changes in {
            "npm version": {"package": {"version": "0.0.0"}},
            "npm name": {"package": {"name": "safepit-sdk"}},
            "npm repository": {"package": {"repository": {"url": "https://github.com/other/safepit"}}},
            "publishConfig": {"package": {"publishConfig": {}}},
            "private": {"package": {"private": True}},
            "has no dist/index.js": {"npm": {"dist/index.js": None}},
            "should not have package/.env": {"npm": {".env": b"x"}},
            "should not have package/test/a.test.ts": {"npm": {"test/a.test.ts": b"x"}},
            "the wheel should not have tests/x.py": {"wheel": {"tests/x.py": b"x"}},
            "the sdist should not have": {"sdist": {"safepit_sdk-0.2.0rc1/.env": b"x"}},
            "the version in the wheel": {"metadata": python.replace("0.2.0rc1", "0.0.0")},
            "the license in the wheel": {"metadata": python.replace("Apache-2.0", "MIT")},
            "marked as private": {"metadata": python + "Classifier: Private :: Do Not Upload\n"},
        }.items():
            with self.subTest(what), self.assertRaisesRegex(ReleaseError, what):
                packages(self.dir, **changes)
                release.check_packages(self.dir, "0.2.0-rc1")

    def test_other_files(self):
        packages(self.dir)
        (self.dir / "extra").touch()
        with self.assertRaisesRegex(ReleaseError, "the content of"):
            release.check_packages(self.dir, "0.2.0-rc1")

    def test_link(self):
        out = io.BytesIO()
        with tarfile.open(fileobj=out, mode="w:gz") as archive:
            info = tarfile.TarInfo("package/x")
            info.type, info.linkname = tarfile.SYMTYPE, "/etc/passwd"
            archive.addfile(info)
        with self.assertRaisesRegex(ReleaseError, "not a file"):
            release.unpack(out.getvalue(), "x.tgz")


class Npm(Case):
    def state(self, versions, tarball=None):
        def get(url):
            if url == "https://registry.npmjs.org/@safepit%2fsdk":
                return None if versions is None else json.dumps({"versions": versions}).encode()
            self.assertEqual(url, "https://registry.example/x.tgz")
            return tarball

        return release.npm_state(self.dir, "0.2.0-rc1", get)

    def entry(self, integrity="sha512-other"):
        return {"0.2.0-rc1": {"dist": {"integrity": integrity, "tarball": "https://registry.example/x.tgz"}}}

    def test_states(self):
        path = packages(self.dir)["npm"]
        same = subprocess.run(["openssl", "dgst", "-sha512", "-binary", str(path)], capture_output=True, check=True).stdout
        self.assertEqual(self.state({"0.1.0": {}}), "new")
        self.assertEqual(self.state(self.entry("sha512-" + base64.b64encode(same).decode())), "same")
        # Packed on another machine: other compression, same files.
        files = {n: c for n, (c, _) in release.unpack(path.read_bytes(), "x.tgz").items()}
        again = tgz(files, level=1)
        self.assertNotEqual(again, path.read_bytes())
        self.assertEqual(self.state(self.entry(), again), "same")
        with self.assertRaisesRegex(ReleaseError, r"other content \(package/README.md\)"):
            self.state(self.entry(), tgz({**files, "package/README.md": b"y"}))
        with self.assertRaisesRegex(ReleaseError, "not its file"):
            self.state(self.entry(), None)
        with self.assertRaisesRegex(ReleaseError, "published by hand"):
            self.state(None)


class Pypi(Case):
    def test_states(self):
        paths = packages(self.dir)
        content = {p.name: p.read_bytes() for k, p in paths.items() if k != "npm"}

        def state(published):
            """{name: bytes} on PyPI; None: no such version."""
            def get(url):
                if url == "https://pypi.org/pypi/safepit-sdk/0.2.0rc1/json":
                    return None if published is None else json.dumps({"urls": [
                        {"filename": n, "url": "https://files.example/" + n, "digests": {"sha256": hashlib.sha256(c).hexdigest()}}
                        for n, c in published.items()]}).encode()
                return published[url.rsplit("/", 1)[1]]
            return release.pypi_state(self.dir, "0.2.0-rc1", get)

        wheel, sdist = paths["wheel"].name, paths["sdist"].name
        self.assertEqual(state(None), "new")
        self.assertEqual(state(content), "same")
        self.assertEqual(state({wheel: content[wheel]}), "new")
        files = {n: c for n, (c, _) in release.unpack(content[sdist], sdist).items()}
        self.assertEqual(state({**content, sdist: tgz(files, level=1)}), "same")
        with self.assertRaisesRegex(ReleaseError, "on PyPI already, with other content"):
            state({**content, wheel: whl({"safepit/__init__.py": b"y"})})
        with self.assertRaisesRegex(ReleaseError, "PyPI has files"):
            state({**content, "safepit_sdk-0.2.0rc1-cp313-none-any.whl": b""})


class Image(unittest.TestCase):
    def state(self, *answer):
        return release.image_state("ghcr.io/x/y:0.2.0", "0.2.0", "abc", lambda _: answer)

    def image(self, version="0.2.0", revision="abc"):
        return {"config": {"Labels": {"org.opencontainers.image.version": version, "org.opencontainers.image.revision": revision}}}

    def test_states(self):
        both = {"linux/amd64": self.image(), "linux/arm64": self.image()}
        self.assertEqual(self.state(0, json.dumps(both), ""), "same")
        for error in ("ERROR: ghcr.io/x/y:0.2.0: not found", "ERROR: failed to fetch anonymous token: 403 Forbidden"):
            self.assertEqual(self.state(1, "", error), "new")
        for error in ("dial tcp: i/o timeout", "500 Internal Server Error", "429 Too Many Requests"):
            with self.subTest(error), self.assertRaisesRegex(ReleaseError, "could not look up"):
                self.state(1, "", error)
        for bad in ({**both, "linux/arm64": self.image(revision="def")}, {**both, "linux/amd64": self.image("0.1.0")},
                    {**both, "linux/amd64": {}}, {"linux/amd64": self.image()}):
            with self.subTest(bad), self.assertRaisesRegex(ReleaseError, "exists"):
                self.state(0, json.dumps(bad), "")


class GitHub(Case):
    """The commands of gh against releases in memory."""

    def setUp(self):
        super().setUp()
        self.releases, self.log, self.lose, self.token_writes = [], [], None, True
        for name in ("sp", "SHA256SUMS", "safepit-gateway@.service"):
            (self.dir / name).write_text(name)

    def gh(self, *args):
        if args[:2] == ("api", "--paginate"):
            return "".join(json.dumps(r) + "\n" for r in self.releases if self.token_writes or not r["draft"])
        if args[:2] == ("release", "create"):
            files = [Path(a) for a in args[args.index("--") + 1:] if Path(a).name != self.lose]
            self.log.append(("create", args[2], "--draft" in args, "--prerelease" in args))
            self.add(args[2], assets=[{"name": f.name, "digest": "sha256:" + hashlib.sha256(f.read_bytes()).hexdigest()} for f in files])
            return ""
        number = int(args[3].rsplit("/", 1)[1])
        self.log.append((args[2], number, *args[4:]))
        if args[2] == "DELETE":
            self.releases = [r for r in self.releases if r["id"] != number]
        return ""

    def add(self, tag, draft=True, assets=()):
        self.releases.append({"id": len(self.log) + 100, "draft": draft, "tag_name": tag, "assets": list(assets)})

    def test_draft_and_publish(self):
        self.add("v0.1.0", draft=False)
        release.require_unreleased("v0.2.0", self.gh)
        release.draft_release(self.dir, "v0.2.0", self.gh)
        release.publish_release("v0.2.0", "true", self.gh)
        self.assertEqual(self.log, [("create", "v0.2.0", True, False),
                                    ("PATCH", 101, "-F", "draft=false", "-f", "make_latest=true")])

    def test_again_after_a_failure(self):
        self.add("v0.2.0-rc1")
        release.draft_release(self.dir, "v0.2.0-rc1", self.gh)
        self.assertEqual(self.log, [("DELETE", 100), ("create", "v0.2.0-rc1", True, True)])

    def test_public_release_is_left_alone(self):
        self.add("v0.2.0", draft=False)
        self.token_writes = False
        for call in (lambda: release.require_unreleased("v0.2.0", self.gh),
                     lambda: release.draft_release(self.dir, "v0.2.0", self.gh),
                     lambda: release.publish_release("v0.2.0", "true", self.gh)):
            with self.assertRaisesRegex(ReleaseError, "public already"):
                call()
        self.assertEqual(self.log, [])

    def test_lost_file(self):
        self.lose = "safepit-gateway@.service"
        with self.assertRaisesRegex(ReleaseError, "uploaded: safepit-gateway@.service"):
            release.draft_release(self.dir, "v0.2.0", self.gh)

    def test_nothing_to_publish(self):
        with self.assertRaisesRegex(ReleaseError, "0 drafts"):
            release.publish_release("v0.2.0", "false", self.gh)
        with self.assertRaises(ReleaseError):
            release.publish_release("v0.2.0", "", self.gh)


if __name__ == "__main__":
    unittest.main()
