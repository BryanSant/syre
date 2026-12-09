package nowline

import "strings"

// readRules recognises searching, reading, listing and comparing files.
var readRules = []rule{
	{names: []string{"grep", "egrep", "fgrep", "rg", "ag", "ack", "ugrep", "findstr", "select-string"}, fn: classifyGrep},
	{names: []string{"find", "fd", "fdfind", "locate", "get-childitem", "gci"}, fn: classifyFind},
	{names: []string{"cat", "head", "tail", "less", "more", "bat", "nl", "get-content", "type", "view", "xxd", "hexdump", "od", "strings", "file", "stat"}, fn: classifyRead},
	{names: []string{"sed", "awk", "perl"}, fn: classifyStreamEdit},
	{names: []string{"wc"}, fn: classifyWC},
	{names: []string{"ls", "tree", "dir", "exa", "eza", "lsd"}, fn: classifyList},
	{names: []string{"diff", "cmp", "colordiff", "delta"}, prio: prioRead, line: "comparing files"},
	{names: []string{"jq", "yq"}, fn: classifyJQ},
}

// classifyGrep names the pattern a search looks for.
func classifyGrep(s step) (int, string) {
	return prioSearch, "searching for " + quoteArg(grepPattern(s.rest))
}

// classifyFind names the name pattern or directory a file search looks in.
func classifyFind(s step) (int, string) {
	p, rest, sub := s.p, s.rest, s.sub
	for i, a := range rest {
		if (a == "-name" || a == "-iname" || a == "-path" || a == "-filter") && i+1 < len(rest) {
			return prioSearch, "finding " + quoteArg(rest[i+1])
		}
	}
	if (p == "fd" || p == "fdfind") && sub != "" {
		return prioSearch, "finding " + quoteArg(sub)
	}
	if sub != "" {
		return prioSearch, "finding files in " + ShortPath(sub, s.c)
	}
	return prioSearch, "finding files"
}

// classifyRead names the file or files a reader reads.
func classifyRead(s step) (int, string) {
	return readLine(s.pos, s.c)
}

// classifyStreamEdit tells an in-place edit (-i) from reading through sed, awk or perl.
func classifyStreamEdit(s step) (int, string) {
	p, pos, c := s.p, s.pos, s.c
	for _, a := range s.rest {
		if a == "-i" || strings.HasPrefix(a, "-i") && p != "awk" {
			var files []string
			if len(pos) > 0 { // pos[0] is the script; "sed -i" alone has neither
				files = filesOnly(pos[1:])
			}
			if len(files) == 1 {
				return prioRead, "editing " + ShortPath(files[0], c)
			}
			return prioRead, "editing files"
		}
	}
	if len(pos) > 1 {
		return readLine(pos[1:], c)
	}
	return prioOther, "running " + p
}

// classifyWC names the file wc counts.
func classifyWC(s step) (int, string) {
	if len(s.pos) == 1 {
		return prioRead, "counting lines in " + ShortPath(s.pos[0], s.c)
	}
	return prioRead, "counting lines"
}

// classifyList names the directory a listing shows.
func classifyList(s step) (int, string) {
	sub := s.sub
	if sub == "" || strings.Trim(sub, "0123456789") == "" {
		return prioRead, "listing files"
	}
	return prioRead, "listing " + ShortPath(sub, s.c)
}

// classifyJQ names the file a JSON or YAML query reads.
func classifyJQ(s step) (int, string) {
	pos := s.pos
	if len(pos) > 1 {
		return prioRead, "reading " + ShortPath(pos[len(pos)-1], s.c)
	}
	return prioOther, "running " + s.p
}

// grepPattern is the pattern a grep-like step searches for: the -e value, else the
// first positional argument after flags that take a value.
func grepPattern(rest []string) string {
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "-e" || a == "--regexp" || a == "-Pattern" || a == "-pattern":
			return at(rest, i+1)
		case a == "-g" || a == "--glob" || a == "-t" || a == "--type" || a == "-A" || a == "-B" || a == "-C" ||
			a == "-m" || a == "--max-count" || a == "--include" || a == "--exclude" || a == "-f" || a == "--context" || a == "-Path":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// filesOnly keeps the arguments that look like file paths, dropping sed scripts.
func filesOnly(pos []string) []string {
	var out []string
	for _, a := range pos {
		if strings.ContainsAny(a, "/\\.") && !strings.HasPrefix(a, "s/") {
			out = append(out, a)
		}
	}
	return out
}

// readLine names what a read step reads: its output, one file, or a count of files.
func readLine(pos []string, c Context) (int, string) {
	switch len(pos) {
	case 0:
		return prioRead, "reading output"
	case 1:
		return prioRead, "reading " + ShortPath(pos[0], c)
	}
	return prioRead, "reading " + plural(len(pos), "file")
}
