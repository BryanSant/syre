package branchtpl

import (
	"encoding/json/v2"
	"os"
	"testing"
	"time"
)

// cases.json is shared with the web UI's branch-template.spec.ts: both render alike.
type tcase struct {
	Tpl  string `json:"tpl"`
	Vars struct {
		Type    string `json:"type"`
		Ref     string `json:"ref"`
		SID     string `json:"sid"`
		Slug    string `json:"slug"`
		User    string `json:"user"`
		Project string `json:"project"`
		Date    string `json:"date"`
	} `json:"vars"`
	Want string `json:"want"`
}

func TestRenderSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []tcase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 10 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		v := Vars{Type: c.Vars.Type, Ref: c.Vars.Ref, SID: c.Vars.SID, Slug: c.Vars.Slug, User: c.Vars.User, Project: c.Vars.Project}
		if c.Vars.Date != "" {
			v.Date, _ = time.Parse("2006-01-02", c.Vars.Date)
		}
		if got := Render(c.Tpl, v); got != c.Want {
			t.Errorf("Render(%q, %+v) = %q, want %q", c.Tpl, c.Vars, got, c.Want)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, ok := range []string{"", "{type}/{ref}-{slug}", "{user}/{ref}", "release/{date}-{sid}"} {
		if err := Validate(ok); err != nil {
			t.Errorf("Validate(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"{type}/{nope}", "{type", "type}", "{ref}{"} {
		if err := Validate(bad); err == nil {
			t.Errorf("Validate(%q) accepted", bad)
		}
	}
}
