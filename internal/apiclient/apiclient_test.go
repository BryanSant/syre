package apiclient

import (
	"net/http"
	"testing"
)

func TestNextLink(t *testing.T) {
	for _, tc := range []struct {
		links []string
		want  string
	}{
		{[]string{`<https://api.github.com/x?page=2>; rel="next", <https://api.github.com/x?page=5>; rel="last"`}, "https://api.github.com/x?page=2"},
		{[]string{`<https://api.github.com/x?page=1>; rel="prev", <https://api.github.com/x?page=3>; rel = "next"`}, "https://api.github.com/x?page=3"},
		{[]string{`<https://api.github.com/x?page=1>; rel="prev"`}, ""},
		// One Link header per relation (as an OCI registry may send), relative targets.
		{[]string{`</v2/a/tags/list?n=1>; rel="prev"`, `</v2/a/tags/list?last=b&n=1>; rel="next"`}, "/v2/a/tags/list?last=b&n=1"},
		{nil, ""},
	} {
		h := http.Header{}
		for _, l := range tc.links {
			h.Add("Link", l)
		}
		if got := NextLink(h); got != tc.want {
			t.Errorf("NextLink(%q) = %q, want %q", tc.links, got, tc.want)
		}
	}
}
