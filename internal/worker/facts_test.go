package worker

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

// The host prober's base facts run no external command, so this stays hermetic.
func TestBaseFactsAndClassification(t *testing.T) {
	facts := HostProber().BaseFacts(context.Background())
	if facts.OSName == "" {
		t.Fatal("expected non-empty OSName")
	}
	if facts.CPUCores <= 0 {
		t.Fatalf("expected CPUCores > 0, got %d", facts.CPUCores)
	}
	if facts.Virtualization == "" {
		t.Fatal("expected non-empty Virtualization")
	}
	if facts.CollectedAt.IsZero() {
		t.Fatal("expected CollectedAt timestamp")
	}

	// Verify classification precedence
	if got := classifyVirtualization(&protocol.MachineFacts{IsWSL: true, IsVM: true}); got != protocol.VirtWSL {
		t.Fatalf("expected wsl, got %s", got)
	}
	if got := classifyVirtualization(&protocol.MachineFacts{IsMacContainer: true, IsContainer: true}); got != protocol.VirtMacContainer {
		t.Fatalf("expected mac_container, got %s", got)
	}
	if got := classifyVirtualization(&protocol.MachineFacts{IsContainer: true}); got != protocol.VirtContainer {
		t.Fatalf("expected container, got %s", got)
	}
	if got := classifyVirtualization(&protocol.MachineFacts{IsVM: true}); got != protocol.VirtVM {
		t.Fatalf("expected vm, got %s", got)
	}
	if got := classifyVirtualization(&protocol.MachineFacts{}); got != protocol.VirtBareMetal {
		t.Fatalf("expected bare_metal, got %s", got)
	}

	// Verify version extractor
	if v := extractVersion("postgres (PostgreSQL) 18.1"); v != "18.1" {
		t.Fatalf("expected 18.1, got %q", v)
	}
	if v := extractVersion("go version go1.27.2 darwin/arm64"); v != "1.27.2" {
		t.Fatalf("expected 1.27.2, got %q", v)
	}
}
