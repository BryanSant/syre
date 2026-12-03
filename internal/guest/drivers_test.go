package guest

import "testing"

func TestParseDockerPS(t *testing.T) {
	raw := `{"ID":"abc123","Names":"devbox","Image":"ubuntu:24.04","State":"running","Labels":"devcontainer.local_folder=/src"}
{"ID":"def456","Names":"/redis","Image":"redis:7","State":"exited","Labels":"com.docker.compose.project=app"}`
	guests, err := parseDockerPS([]byte(raw))
	if err != nil {
		t.Fatalf("parseDockerPS: %v", err)
	}
	if len(guests) != 2 {
		t.Fatalf("expected 2 guests, got %d", len(guests))
	}
	if guests[0].Target != "devbox" || guests[0].State != "running" || !guests[0].IsDevContainer {
		t.Fatalf("unexpected docker devbox: %+v", guests[0])
	}
	if guests[1].Target != "redis" || guests[1].State != "stopped" || guests[1].IsDevContainer {
		t.Fatalf("unexpected docker redis: %+v", guests[1])
	}
}

func TestParsePodmanPS(t *testing.T) {
	raw := `[{"Id":"111","Names":["fedora-dev"],"Image":"fedora:41","State":"running","Labels":{"devcontainer.metadata":"{}"}}]`
	guests, err := parsePodmanPS([]byte(raw))
	if err != nil {
		t.Fatalf("parsePodmanPS: %v", err)
	}
	if len(guests) != 1 || guests[0].Target != "fedora-dev" || !guests[0].IsDevContainer || guests[0].State != "running" {
		t.Fatalf("unexpected podman guests: %+v", guests)
	}
}

func TestParseAppleContainerList(t *testing.T) {
	raw := `[{"configuration":{"id":"linux-dev","image":{"reference":"ubuntu:24.04"}},"status":"running"}]`
	guests, err := parseAppleContainerList([]byte(raw))
	if err != nil {
		t.Fatalf("parseAppleContainerList: %v", err)
	}
	if len(guests) != 1 || guests[0].Kind != KindAppleContainer || guests[0].Target != "linux-dev" || guests[0].State != "running" {
		t.Fatalf("unexpected apple container guests: %+v", guests)
	}
}

func TestParseLimaList(t *testing.T) {
	raw := "{\"name\":\"default\",\"status\":\"Running\",\"arch\":\"aarch64\"}\n{\"name\":\"ubuntu\",\"status\":\"Stopped\",\"arch\":\"x86_64\"}\n"
	guests, err := parseLimaList([]byte(raw))
	if err != nil {
		t.Fatalf("parseLimaList: %v", err)
	}
	if len(guests) != 2 {
		t.Fatalf("expected 2 lima guests, got %d", len(guests))
	}
	if guests[0].Target != "default" || guests[0].Arch != "arm64" || guests[0].State != "running" {
		t.Fatalf("unexpected lima[0]: %+v", guests[0])
	}
	if guests[1].Target != "ubuntu" || guests[1].Arch != "amd64" || guests[1].State != "stopped" {
		t.Fatalf("unexpected lima[1]: %+v", guests[1])
	}
}

func TestParseOrbList(t *testing.T) {
	raw := `[{"name":"ubuntu","state":"running","default":true,"image":{"distro":"ubuntu","version":"24.04","arch":"arm64"}}]`
	guests, err := parseOrbList([]byte(raw))
	if err != nil {
		t.Fatalf("parseOrbList: %v", err)
	}
	if len(guests) != 1 || !guests[0].IsDefault || guests[0].Arch != "arm64" || guests[0].State != "running" {
		t.Fatalf("unexpected orb guests: %+v", guests)
	}
}

func TestParsePodmanMachineList(t *testing.T) {
	raw := `[{"Name":"podman-machine-default*","Default":true,"Running":true}]`
	guests, err := parsePodmanMachineList([]byte(raw))
	if err != nil {
		t.Fatalf("parsePodmanMachineList: %v", err)
	}
	if len(guests) != 1 || guests[0].Target != "podman-machine-default" || !guests[0].IsDefault || guests[0].State != "running" {
		t.Fatalf("unexpected podman machine guests: %+v", guests)
	}
}
