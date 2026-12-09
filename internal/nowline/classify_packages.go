package nowline

import "strings"

// packageRules recognises language package managers and system package managers.
var packageRules = []rule{
	{names: []string{"bundle", "bundler"}, fn: classifyRubyBundle},
	{names: []string{"gem", "composer", "cpan", "cpanm", "luarocks", "opam", "cabal", "stack", "pub", "dart", "flutter", "elm", "nimble", "vcpkg", "conan"}, fn: classifyLangPackages},
	{names: []string{"brew", "apt", "apt-get", "yum", "dnf", "pacman", "apk", "zypper", "port", "choco", "winget", "scoop", "pod", "snap", "nix-env"}, fn: classifySystemPackages},
}

// classifyRubyBundle recognises a Ruby bundler install.
func classifyRubyBundle(s step) (int, string) {
	sub := s.sub
	if sub == "" || sub == "install" || sub == "update" || sub == "add" {
		return prioInstall, "installing deps"
	}
	return prioOther, "bundle " + sub
}

// classifyLangPackages recognises a language package manager or SDK subcommand.
func classifyLangPackages(s step) (int, string) {
	switch s.sub {
	case "install", "require", "add", "get", "update", "i", "deps", "restore", "upgrade":
		return prioInstall, "installing deps"
	case "test":
		return prioTest, "running tests"
	case "build", "compile":
		return prioBuild, "building"
	case "run":
		return prioRun, "running the program"
	case "analyze", "format":
		return prioLint, map[string]string{"analyze": "analyzing", "format": "formatting"}[s.sub]
	}
	return prioOther, strings.TrimSpace(s.p + " " + s.sub)
}

// classifySystemPackages recognises a system package manager's install.
func classifySystemPackages(s step) (int, string) {
	switch s.sub {
	case "install", "add", "-S", "upgrade", "update", "reinstall", "i":
		return prioInstall, "installing deps"
	}
	if s.p == "pacman" && strings.HasPrefix(at(s.rest, 0), "-S") {
		return prioInstall, "installing deps"
	}
	return prioOther, strings.TrimSpace(s.p + " " + s.sub)
}
