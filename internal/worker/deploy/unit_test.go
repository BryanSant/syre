package deploy

import (
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/guard"
)

func TestUnitFile(t *testing.T) {
	linuxPaths(t)
	e := envDir{dir: "/home/u/.syre/deploys/shop/prod", project: "shop", environment: "prod"}
	sv := protocol.DeployService{Name: "api", Kind: protocol.ServiceBinary, Artifact: protocol.DeployArtifact{Name: "api-linux-amd64"},
		Run: `{bin} serve --dsn "$DSN" --rate 50% --path 'a b' \x`, SecretSet: "api"}
	text := unitFile(e, sv, "rl7", 100)
	for _, want := range []string{
		"Description=Syre deploy shop/prod: api\n",
		"Slice=syre-deploys.slice\n",
		"WorkingDirectory=/home/u/.syre/deploys/shop/prod/current/api\n",
		"Environment=SYRE_RELEASE=rl7 SYRE_SERVICE=api\n",
		"EnvironmentFile=/home/u/.syre/deploys/shop/prod/current/api/secrets.env\n",
		`ExecStart=/bin/sh -c "exec '/home/u/.syre/deploys/shop/prod/current/api/api-linux-amd64' serve --dsn \"$$DSN\" --rate 50%% --path 'a b' \\x"` + "\n",
		"Restart=on-failure\n",
		"OOMScoreAdjust=100\n",
		"[Install]\nWantedBy=default.target\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("unit lacks %q:\n%s", want, text)
		}
	}
	// Deployed services are never in the worker slice that holds agent sessions.
	if strings.Contains(text, "syre-workers.slice") {
		t.Fatalf("a deployed service in the worker slice:\n%s", text)
	}
	sv.SecretSet = ""
	if strings.Contains(unitFile(e, sv, "rl7", 0), "EnvironmentFile") {
		t.Fatal("an EnvironmentFile for a service without secrets")
	}
	// A quote in the artifact's path is shell-quoted.
	if got := shellQuote("/a/it's"); got != `'/a/it'\''s'` {
		t.Fatalf("shellQuote %s", got)
	}
}

func TestUnitNames(t *testing.T) {
	for _, tc := range []struct{ project, want string }{
		{"shop", "syre-deploy-shop.prod.api.service"},
		{"Factory", "syre-deploy-factory-"},
		{"My Shop!", "syre-deploy-my-shop-"},
		{"日本", "syre-deploy-p"},
	} {
		got := UnitName(projectKey(tc.project), "prod", "api")
		if !strings.HasPrefix(got, tc.want) || !strings.HasSuffix(got, ".prod.api.service") || !guard.IsDeployUnit(got) {
			t.Fatalf("%q: %q", tc.project, got)
		}
		for _, r := range strings.TrimSuffix(got, ".service") {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				t.Fatalf("%q: unit name %q has %q", tc.project, got, r)
			}
		}
	}
	if projectKey("My Shop!") == projectKey("my shop?") {
		t.Fatal("two project names share a key")
	}
	if guard.IsDeployUnit("syre-deploy-1234-5.scope") || guard.IsDeployUnit("syre-task-1-2.scope") {
		t.Fatal("a session's scope taken for a deployed service")
	}
}

func TestEnvFile(t *testing.T) {
	text, err := envFile(protocol.SecretValues{"B": "plain value", "A": `it's $HOME "q" \n`, "C": "two\nlines"})
	if err != nil {
		t.Fatal(err)
	}
	want := "A=\"it's \\$HOME \\\"q\\\" \\\\n\"\nB='plain value'\nC=\"two\nlines\"\n"
	if text != want {
		t.Fatalf("env file\n%s\nwant\n%s", text, want)
	}
	if _, err := envFile(protocol.SecretValues{"BAD KEY": "x"}); err == nil {
		t.Fatal("a bad key was written")
	}
}

func TestTailOf(t *testing.T) {
	long := strings.Repeat("line of the service's output\n", 400)
	got := tailOf(long)
	if len(got) > protocol.DeployTailMax || !strings.HasPrefix(got, "line") || !strings.HasSuffix(got, "output\n") {
		t.Fatalf("tail %d bytes: %q", len(got), got[:40])
	}
}
