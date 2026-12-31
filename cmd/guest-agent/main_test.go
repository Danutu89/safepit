package main

import "testing"

func TestInitDecision(t *testing.T) {
	tests := []struct {
		name        string
		initFlag    bool
		initChild   bool
		pid         int
		procMounted bool
		wantRunInit bool
		wantInVM    bool
	}{
		{"bare kernel boot", false, false, 1, false, true, true},
		{"container entrypoint pid 1", false, false, 1, true, false, false},
		{"explicit init in container", true, false, 1, true, true, true},
		{"explicit init as non-pid1", true, false, 4242, true, true, true},
		{"init child", false, true, 2, true, false, true},
		{"normal process without proc", false, false, 4242, false, false, false},
		{"normal process with proc", false, false, 4242, true, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runInit, inVM := initDecision(tc.initFlag, tc.initChild, tc.pid, tc.procMounted)
			if runInit != tc.wantRunInit || inVM != tc.wantInVM {
				t.Fatalf("initDecision(%v, %v, %d, %v) = (%v, %v), want (%v, %v)",
					tc.initFlag, tc.initChild, tc.pid, tc.procMounted,
					runInit, inVM, tc.wantRunInit, tc.wantInVM)
			}
		})
	}
}

func TestGCPercent(t *testing.T) {
	for name, tc := range map[string]struct {
		inVM    bool
		env     map[string]string
		percent int
		ok      bool
	}{
		"in a VM":                 {true, nil, 25, true},
		"in a VM with GOGC":       {true, map[string]string{"GOGC": "off"}, 0, false},
		"in a VM with GOGC empty": {true, map[string]string{"GOGC": ""}, 25, true},
		"elsewhere":               {false, nil, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			percent, ok := gcPercent(tc.inVM, func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
			if percent != tc.percent || ok != tc.ok {
				t.Errorf("%d, %v", percent, ok)
			}
		})
	}
}
