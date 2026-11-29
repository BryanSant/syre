package chat

import "testing"

func TestIsProbeDir(t *testing.T) {
	for dir, want := range map[string]bool{
		"/var/tmp/syre-acp-probe-grok-3057994537":         true,
		"/private/var/tmp/syre-acp-probe-agy-1/sub":       true,
		`C:\Users\b\AppData\Local\Temp\syre-agy-usage-12`: true,
		"/Users/b/src/oss/syre":                           false,
		"/var/tmp/syre-dev":                               false,
		"":                                                false,
	} {
		if got := IsProbeDir(dir); got != want {
			t.Errorf("IsProbeDir(%q) = %v, want %v", dir, got, want)
		}
	}
}
