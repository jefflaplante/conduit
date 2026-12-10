//go:build linux

package main

import (
	"reflect"
	"testing"
)

func TestGatewayAncestor_FalseUnderGoTest(t *testing.T) {
	// The test binary is run by `go test`, not by a gateway binary.
	if gatewayAncestor() {
		t.Fatal("gatewayAncestor true under go test")
	}
}

func TestAncestorPIDs_IncludesPID1(t *testing.T) {
	parents := map[int]int{50: 7, 7: 1, 1: 0}
	parent := func(pid int) int { return parents[pid] }
	cases := []struct {
		start int
		want  []int
	}{
		// Bash tool child of a gateway that runs under an init (tini).
		{50, []int{50, 7, 1}},
		// Bash tool child of a gateway that is itself PID 1 (container
		// without an init): PID 1 must be checked.
		{1, []int{1}},
		// docker/kubectl exec: the parent is outside the PID namespace.
		{0, nil},
	}
	for _, c := range cases {
		if got := ancestorPIDs(c.start, parent); !reflect.DeepEqual(got, c.want) {
			t.Errorf("ancestorPIDs(%d) = %v, want %v", c.start, got, c.want)
		}
	}
}

func TestAncestorPIDs_Bounded(t *testing.T) {
	// A parent loop must not walk forever.
	if got := ancestorPIDs(5, func(int) int { return 5 }); len(got) != 64 {
		t.Fatalf("len = %d, want 64", len(got))
	}
}
