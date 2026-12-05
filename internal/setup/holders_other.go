//go:build !windows && !linux

package setup

// FileHolders finds nothing here. macOS deletes an open file and a process's working
// directory anyway (Unix semantics), so a purge is never held by another process; what
// can fail it is a permission or a mount point, which no holder explains. Naming the
// processes would need libproc's proc_pidinfo (PROC_PIDVNODEPATHINFO for the working
// directory, PROC_PIDFDVNODEPATHINFO per descriptor), which works for this user's
// processes without root but needs cgo, or `lsof`. A --purge that fails names the Syre
// processes of the home that still run instead.
func FileHolders(string) []Holder { return nil }
