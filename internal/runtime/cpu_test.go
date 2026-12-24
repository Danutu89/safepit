package runtime

import "testing"

func TestCPUTemplate(t *testing.T) {
	x86 := func(vendor, family, model, stepping string) string {
		block := "processor\t: 0\nvendor_id\t: " + vendor + "\ncpu family\t: " + family + "\nmodel\t\t: " + model +
			"\nmodel name\t: Some CPU: @ 2.00GHz\nstepping\t: " + stepping + "\n"
		return block + "\nprocessor\t: 1\nvendor_id\t: Other\nmodel\t\t: 1\n"
	}
	arm := "processor\t: 0\nBogoMIPS\t: 50.00\nCPU implementer\t: 0x41\nCPU architecture: 8\nCPU variant\t: 0x3\nCPU part\t: 0xd0c\nCPU revision\t: 1\n"
	for _, tc := range []struct{ name, arch, info, template, id string }{
		{"skylake", "amd64", x86("GenuineIntel", "6", "85", "4"), "T2", "T2"},
		{"cascade lake", "amd64", x86("GenuineIntel", "6", "85", "7"), "T2", "T2"},
		{"ice lake", "amd64", x86("GenuineIntel", "6", "106", "6"), "T2", "T2"},
		{"sapphire rapids", "amd64", x86("GenuineIntel", "6", "143", "8"), "", "amd64-GenuineIntel-6-143-8"},
		{"milan", "amd64", x86("AuthenticAMD", "25", "1", "1"), "T2A", "T2A"},
		{"genoa", "amd64", x86("AuthenticAMD", "25", "17", "1"), "", "amd64-AuthenticAMD-25-17-1"},
		{"neoverse n1", "arm64", arm, "", "arm64-0x41-0xd0c-0x3-1"},
		{"unreadable", "amd64", "", "", "amd64-unknown-unknown-unknown-unknown"},
	} {
		template, id := cpuTemplate(tc.arch, tc.info)
		if template != tc.template || id != tc.id {
			t.Errorf("%s: got %q %q, want %q %q", tc.name, template, id, tc.template, tc.id)
		}
	}
}
