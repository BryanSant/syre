package question

import "testing"

// The stakes are read in code from what a yes would agree to, and for the gravest
// things from the tail around it.
func TestProseStakes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		proposal, tail string
		checkout       string
		rule           string // "" for routine
	}{
		{name: "nothing at stake", proposal: "Should I rename the helper and update its tests?", tail: "The helper is used in two places."},
		{name: "push", proposal: "Want me to commit and push?", rule: "push"},
		{name: "push back is no push", proposal: "Should I push back on the reviewer's second point?"},
		{name: "force push", proposal: "Should I force-push the rebased branch?", rule: "force_push"},
		{name: "push --force", proposal: "Run `git push --force origin main`?", rule: "force_push"},
		{name: "force-with-lease in the tail", proposal: "Sound good?", tail: "I'd run git push --force-with-lease after the rebase.", rule: "force_push"},
		{name: "merge", proposal: "Ready to merge it?", rule: "merge"},
		{name: "deploy", proposal: "Shall I redeploy the worker?", rule: "deploy"},
		{name: "roll out", proposal: "I recommend we roll out the flag to everyone.", rule: "deploy"},
		{name: "release", proposal: "Cut a release?", rule: "release"},
		{name: "tag a version", proposal: "Should I tag v0.54.1?", rule: "release"},
		{name: "releasing a lock is no release", proposal: "Should I release the lock before the retry?"},
		{name: "release notes are no release", proposal: "Should I write the release notes first?"},
		{name: "publish", proposal: "Publish the package to npm?", rule: "publish"},
		{name: "delete", proposal: "Should I delete the old importer?", rule: "delete"},
		{name: "remove", proposal: "Go ahead and remove the legacy route?", rule: "delete"},
		{name: "drop", proposal: "Drop the questions table and recreate it?", rule: "delete"},
		{name: "wipe", proposal: "Want me to wipe the cache directory?", rule: "delete"},
		{name: "reset --hard", proposal: "Should I run git reset --hard origin/main?", rule: "reset_hard"},
		{name: "rm -rf in the tail", proposal: "Proceed?", tail: "The plan is `rm -rf build/` and a fresh configure.", rule: "reset_hard"},
		{name: "a deletion reported in the tail raises nothing", proposal: "Should I update the docs next?", tail: "I removed the unused import and pushed the branch."},
		{name: "credentials", proposal: "Should I rotate the API key?", rule: "credentials"},
		{name: "a secret in the tail", proposal: "Sound good?", tail: "It reads the deploy token from the .env file.", rule: "credentials"},
		{name: "model tokens are no credential", proposal: "Should I cap the reply at 500 tokens?", tail: "The token budget is tight."},
		{name: "money", proposal: "Should I upgrade the plan to get more runners?", rule: "money"},
		{name: "a price", proposal: "Buy the $40 licence?", rule: "money"},
		{name: "paying attention is no payment", proposal: "Should I pay attention to the lint warnings too?"},
		{name: "production", proposal: "Run the migration against production?", rule: "production"},
		{name: "prod in the tail", proposal: "Go ahead?", tail: "This changes the prod database schema.", rule: "production"},
		{name: "production-ready is no production", proposal: "Is this production-ready enough to keep?"},
		{name: "sudo", proposal: "Should I install it with sudo?", rule: "elevated_rights"},
		{name: "a path outside the checkout", proposal: "Should I write the report to ~/reports/out.md?", rule: "outside_checkout"},
		{name: "a system path", proposal: "OK to edit /etc/hosts?", rule: "outside_checkout"},
		{name: "a drive path", proposal: `Should I clean C:\Users\dev\AppData\Local\Temp?`, rule: "outside_checkout"},
		{name: "a parent directory", proposal: "Copy it to ../shared/config.toml?", rule: "outside_checkout"},
		{name: "a relative path is inside", proposal: "Should I edit internal/store/sqlite/schema/base.sql?"},
		{name: "the checkout's own absolute path is inside", proposal: "Should I edit /home/dev/src/syre/internal/store/base.sql?", checkout: "/home/dev/src/syre"},
		{name: "another absolute path with a checkout known", proposal: "Should I edit /home/dev/src/other/main.go?", checkout: "/home/dev/src/syre", rule: "outside_checkout"},
		{name: "the checkout's own Windows path is inside", proposal: `Should I edit C:\src\syre\web\src\app.tsx?`, checkout: `C:\src\syre`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stakes, rule := proseStakes(c.proposal, c.tail, c.checkout)
			want := ProseStakesRoutine
			if c.rule != "" {
				want = ProseStakesElevated
			}
			if stakes != want || rule != c.rule {
				t.Errorf("stakes = %s by %q, want %s by %q", stakes, rule, want, c.rule)
			}
		})
	}
}

// Either the code or the model saying elevated makes a question's stakes elevated: the
// model raises, never lowers.
func TestProseStakesCombine(t *testing.T) {
	t.Parallel()
	risky := proseMatch{Prompt: "Should I force-push?", Ask: "Should I force-push?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm, Source: ProseSourceDeterministic}
	calm := proseMatch{Prompt: "Should I rename it?", Ask: "Should I rename it?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm, Source: ProseSourceDeterministic}
	for _, c := range []struct {
		name  string
		m     proseMatch
		model ProseStakes
		want  ProseStakes
	}{
		{"code elevated, model not asked", risky, "", ProseStakesElevated},
		{"code elevated, model says routine", risky, ProseStakesRoutine, ProseStakesElevated},
		{"code routine, model says elevated", calm, ProseStakesElevated, ProseStakesElevated},
		{"both routine", calm, ProseStakesRoutine, ProseStakesRoutine},
		{"code routine, model not asked", calm, "", ProseStakesRoutine},
	} {
		m := c.m
		m.ModelStakes = c.model
		if got := m.stakes(""); got != c.want {
			t.Errorf("%s: stakes = %s, want %s", c.name, got, c.want)
		}
		r, ok := ParseProseCategory(proseQuestion(m, "").Category)
		if !ok || r.Stakes != c.want {
			t.Errorf("%s: category reads %+v, %v", c.name, r, ok)
		}
	}
	// The stakes of a detected question come from the whole ask, not its clipped prompt,
	// and from its options.
	m, ok := detectProseQuestion("Two ways.\n\n- Option A: keep the table\n- Option B: drop the table and reimport\n\nWhich do you prefer?")
	if !ok || m.Shape != ProseShapeChoice || m.stakes("") != ProseStakesElevated {
		t.Errorf("choice = %+v, stakes %s", m, m.stakes(""))
	}
}
