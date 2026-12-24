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
