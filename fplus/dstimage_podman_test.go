package fplus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// -from docker:TAG on a podman-only machine reads podman's images, and the reverse; neither installed says so.
func TestContainerCLIFallsBack(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := containerCLI("docker"); err == nil || !strings.Contains(err.Error(), "neither is installed") {
		t.Fatalf("none: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := containerCLI("docker"); err != nil || got != "podman" {
		t.Fatalf("docker on a podman machine: %q %v", got, err)
	}
	if got, err := containerCLI("podman"); err != nil || got != "podman" {
		t.Fatalf("podman: %q %v", got, err)
	}
}

// A job's status says the fault plan the machines applied, so a -fault-plan never looks ignored.
func TestPlanUsedLine(t *testing.T) {
	got := planUsedLine(map[string]any{"fault_plan_used": map[string]any{"schedules": []any{"a", "b"}, "window": map[string]any{"from_ms": 100.0, "to_ms": 900.0}}})
	if got != "  fault plan applied: 2 schedule(s) in 100-900 ms" {
		t.Fatalf("%q", got)
	}
	if got := planUsedLine(map[string]any{"fault_plan_used": map[string]any{"schedules": nil, "window": map[string]any{"how": "phase collect", "arms": []any{1, 2}}}}); got != "  fault plan applied: phase collect" {
		t.Fatalf("%q", got)
	}
	if planUsedLine(map[string]any{}) != "" {
		t.Fatal("no plan, no line")
	}
}
