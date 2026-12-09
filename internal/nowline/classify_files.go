package nowline

// fileRules recognises file-system changes: creating, removing, moving, copying,
// linking, permissions and archives.
var fileRules = []rule{
	{names: []string{"mkdir", "md", "new-item", "touch"}, fn: classifyCreate},
	{names: []string{"rm", "rmdir", "del", "rd", "remove-item", "unlink", "trash"}, fn: classifyRemove},
	{names: []string{"mv", "move", "ren", "rename", "move-item"}, fn: classifyMove},
	{names: []string{"cp", "copy", "rsync", "scp", "copy-item", "xcopy", "robocopy"}, fn: classifyCopy},
	{names: []string{"chmod", "chown", "chgrp", "icacls"}, prio: prioFS, line: "changing permissions"},
	{names: []string{"ln"}, fn: classifyLink},
	{names: []string{"tar", "zip", "unzip", "gzip", "gunzip", "7z", "xz"}, prio: prioFS, line: "unpacking archives"},
}

// classifyCreate names the file or directory a step creates.
func classifyCreate(s step) (int, string) {
	return prioFS, "creating " + ShortPath(at(s.pos, 0), s.c)
}

// classifyRemove names what a step removes.
func classifyRemove(s step) (int, string) {
	return prioFS, "removing " + many(s.pos, s.c)
}

// classifyMove names the first thing a step moves.
func classifyMove(s step) (int, string) {
	return prioFS, "moving " + ShortPath(at(s.pos, 0), s.c)
}

// classifyCopy names the first thing a step copies.
func classifyCopy(s step) (int, string) {
	return prioFS, "copying " + ShortPath(at(s.pos, 0), s.c)
}

// classifyLink names the target a step links.
func classifyLink(s step) (int, string) {
	return prioFS, "linking " + ShortPath(at(s.pos, 0), s.c)
}

// many names one file by path, or counts several.
func many(pos []string, c Context) string {
	switch len(pos) {
	case 0:
		return "files"
	case 1:
		return ShortPath(pos[0], c)
	}
	return plural(len(pos), "file")
}
