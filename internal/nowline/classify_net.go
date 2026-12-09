package nowline

import "strings"

// netRules recognises network fetches, containers, cloud and deploy CLIs, and process
// and shell utilities.
var netRules = []rule{
	{names: []string{"curl", "wget", "http", "https", "xh", "invoke-webrequest", "iwr", "invoke-restmethod", "irm"}, fn: classifyFetch},
	{names: []string{"docker", "podman", "nerdctl", "docker-compose"}, fn: classifyContainer},
	{names: []string{"kubectl", "helm", "terraform", "tofu", "pulumi", "ansible-playbook", "aws", "gcloud", "az", "fly", "flyctl", "vercel", "wrangler"}, fn: classifyCloudCLI},
	{names: []string{"sleep", "start-sleep", "wait"}, prio: prioEcho, line: "waiting"},
	{names: []string{"kill", "pkill", "killall", "taskkill", "stop-process"}, prio: prioFS, line: "stopping processes"},
	{names: []string{"ps", "pgrep", "top", "htop", "lsof", "netstat", "ss"}, prio: prioRead, line: "checking processes"},
	{names: []string{"echo", "printf", "write-output", "write-host", "say"}, prio: prioEcho, line: "printing"},
	{names: []string{"which", "where", "whereis"}, fn: classifyWhich},
	{names: []string{"open", "xdg-open", "start"}, fn: classifyOpen},
}

// classifyFetch names the host a download fetches from.
func classifyFetch(s step) (int, string) {
	for _, a := range s.pos {
		if strings.Contains(a, "://") || strings.Contains(a, ".") {
			return prioRun, "fetching " + host(a)
		}
	}
	return prioRun, "fetching a URL"
}

// classifyContainer recognises a container engine or compose step.
func classifyContainer(s step) (int, string) {
	p, sub := s.p, s.sub
	if p == "docker-compose" || sub == "compose" {
		for _, a := range s.pos {
			switch a {
			case "up", "start":
				return prioRun, "starting containers"
			case "down", "stop":
				return prioRun, "stopping containers"
			case "build":
				return prioBuild, "building images"
			}
		}
		return prioRun, "docker compose"
	}
	switch sub {
	case "build", "buildx":
		return prioBuild, "building an image"
	case "run":
		return prioRun, "running a container"
	case "pull":
		return prioInstall, "pulling images"
	}
	return prioOther, strings.TrimSpace(p + " " + sub)
}

// classifyCloudCLI names a cloud or deploy CLI step by its program and subcommand.
func classifyCloudCLI(s step) (int, string) {
	return prioRun, strings.TrimSpace(s.p + " " + s.sub)
}

// classifyWhich names the program a lookup looks for.
func classifyWhich(s step) (int, string) {
	return prioRead, "looking up " + at(s.pos, 0)
}

// classifyOpen names what a step opens.
func classifyOpen(s step) (int, string) {
	return prioRun, "opening " + ShortPath(at(s.pos, 0), s.c)
}
