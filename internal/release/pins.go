package release

// Pins are the versions of what a release runs sandboxes with, as
// scripts/selfhost.sh installs them (a test keeps both the same). `sp release
// pins` prints those of this build, so that sp server upgrade learns from the
// new sp what it wants.
type Pins struct {
	Firecracker Runtime `json:"firecracker"`
	GVisor      Runtime `json:"gvisor"`
	// Kernel is the version of the guest kernel of Firecracker.
	Kernel string `json:"kernel"`
}

// Runtime is a download of a runtime, for each machine (uname -m: x86_64,
// aarch64). Digest is "sha256:<hex>" or "sha512:<hex>" of the archive.
type Runtime struct {
	Version string            `json:"version"`
	URL     map[string]string `json:"url"`
	Digest  map[string]string `json:"digest"`
}

const (
	fcVersion = "v1.19.0"
	fcURL     = "https://github.com/firecracker-microvm/firecracker/releases/download/" + fcVersion + "/firecracker-" + fcVersion + "-"
	gvVersion = "20261221"
	gvURL     = "https://storage.googleapis.com/gvisor/releases/release/" + gvVersion + "/"
)

// CurrentPins are the pins of this build.
func CurrentPins() Pins {
	return Pins{
		Firecracker: Runtime{
			Version: fcVersion,
			URL:     map[string]string{"x86_64": fcURL + "x86_64.tgz", "aarch64": fcURL + "aarch64.tgz"},
			Digest: map[string]string{
				"x86_64":  "sha256:400ed33374acad0ab938d0462bfcc4b86a972ea0ae36c8caaab2cf9dc9df5d4a",
				"aarch64": "sha256:73ff6d342a3a318c8c233325dbcbc422ee40713ea174d53c190bf76cd2f6d19d",
			},
		},
		// The bzip2 archive: Go reads it without another program.
		GVisor: Runtime{
			Version: gvVersion,
			URL:     map[string]string{"x86_64": gvURL + "x86_64/gvisor.tar.bz2", "aarch64": gvURL + "aarch64/gvisor.tar.bz2"},
			Digest: map[string]string{
				"x86_64":  "sha512:65c0f20ad32e048f78b9cd93f9802a2fb6d6ba22cc1e2cd9036efd5b091c2605775bcb8d666ec7157335969bd829e7e4b8509f51ab0cb53ef2265becf8f92f2c",
				"aarch64": "sha512:f8c2cb8dfd305162577ea301d88d0b3d8f393eb19ea9e6f849b4bf6a43fd9c101e2ea6e47f5cbb857c9f6550c905fe5c11d815cd14ce7ce88a59327e2e8ea9a6",
			},
		},
		Kernel: "6.1.155",
	}
}
