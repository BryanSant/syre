package controller

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// textMentionsResource answers as the word-boundary expressions it replaced did.
func TestTextMentionsResourceMatchesWordBoundaries(t *testing.T) {
	r := &store.Resource{Name: "Postgres", Port: 5432}
	nameRE := regexp.MustCompile(`(^|[^a-z0-9_.-])postgres($|[^a-z0-9_-])`)
	portRE := regexp.MustCompile(`(^|[^0-9])` + strconv.Itoa(r.Port) + `($|[^0-9])`)
	for _, text := range []string{
		"postgres", "restart Postgres now", "stop postgres.", "(postgres)",
		"postgresql", "my.postgres", "pg-postgres", "postgres_db", "postgres-x",
		"postgres.conf", "use postgresql and postgres", "x postgresql postgres",
		"port 5432", ":5432/db", "15432", "54321", "listen 54325432 and 5432",
		"", "nothing here",
	} {
		lower := strings.ToLower(text)
		want := strings.TrimSpace(text) != "" && (nameRE.MatchString(lower) || portRE.MatchString(lower))
		if got := textMentionsResource(text, r); got != want {
			t.Errorf("textMentionsResource(%q) = %v, want %v", text, got, want)
		}
	}
}
