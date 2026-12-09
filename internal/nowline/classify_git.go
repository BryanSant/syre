package nowline

import "strings"

// gitRules recognises git and the GitHub/GitLab CLIs.
var gitRules = []rule{
	{names: []string{"git"}, fn: classifyGit},
	{names: []string{"gh", "glab", "hub"}, fn: classifyForgeCLI},
}

// classifyGit names a git subcommand; history-changing ones rank above reads.
func classifyGit(st step) (int, string) {
	s, srest := gitSub(st.t)
	switch s {
	case "commit", "push", "merge", "rebase", "cherry-pick", "revert", "tag", "am":
		return prioGitPush, "git " + s
	case "grep":
		return prioSearch, "searching for " + quoteArg(at(positional(srest), 0))
	case "":
		return prioGit, "git"
	}
	return prioGit, "git " + s
}

// gitSub returns a git step's subcommand and the arguments after it, skipping global
// options.
func gitSub(t []string) (string, []string) {
	for i := 1; i < len(t); i++ {
		a := t[i]
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a, t[i+1:]
		}
	}
	return "", nil
}

// classifyForgeCLI names a forge CLI step by up to two command words ("gh pr create"),
// stopping at the first argument that looks like a ref, path or URL.
func classifyForgeCLI(s step) (int, string) {
	words := []string{s.p}
	for _, a := range s.pos {
		if len(words) == 3 || strings.ContainsAny(a, "/.:#") {
			break
		}
		words = append(words, a)
	}
	return prioGH, strings.Join(words, " ")
}
