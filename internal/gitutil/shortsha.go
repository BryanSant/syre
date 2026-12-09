package gitutil

// ShortSHA is the 12-character abbreviation of a commit SHA that Syre shows in
// notes, logs and summaries; a shorter value is returned as is.
func ShortSHA(sha string) string {
	return sha[:min(len(sha), 12)]
}
