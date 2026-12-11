package question

import (
	"slices"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// The synthetic fixtures: what raises a question and what does not, by which rule, in
// which shape, with which options and recommendation.
func TestProseFixtures(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, f := range proseFixtures {
		if seen[f.name] {
			t.Fatalf("fixture %q is listed twice", f.name)
		}
		seen[f.name] = true
		t.Run(f.name, func(t *testing.T) {
			got, ok := detectProseQuestion(f.text)
			if f.rule == "" {
				if ok {
					t.Fatalf("raised a question (rule %s, shape %s, prompt %q), want none", got.Rule, got.Shape, got.Prompt)
				}
				return
			}
			if !ok {
				t.Fatalf("raised nothing, want rule %s shape %s", f.rule, f.shape)
			}
			if got.Rule != f.rule || got.Shape != f.shape {
				t.Errorf("rule %s shape %s, want rule %s shape %s (prompt %q)", got.Rule, got.Shape, f.rule, f.shape, got.Prompt)
			}
			if got.Recommendation != f.recommendation {
				t.Errorf("recommendation = %q, want %q", got.Recommendation, f.recommendation)
			}
			var labels []string
			recommended := ""
			for _, o := range got.Options {
				labels = append(labels, o.Label)
				if o.Recommended {
					recommended = o.Label
				}
			}
			if !slices.Equal(labels, f.options) {
				t.Errorf("options = %q, want %q", labels, f.options)
			}
			if recommended != f.recommended {
				t.Errorf("recommended = %q, want %q", recommended, f.recommended)
			}
		})
	}
}

// A detected question is stored with its shape's options, a typed answer always
// allowed, and a category that reads back as its rule and shape.
func TestProseQuestionOptions(t *testing.T) {
	t.Parallel()
	confirm := proseQuestion(proseMatch{Prompt: "Sound good?", Rule: proseRuleQuestionMark, Shape: ProseShapeConfirm, Recommendation: "I'd rename the package."})
	if len(confirm.Options) != 2 || confirm.Options[0].ID != proseOptionGoAhead || confirm.Options[1].ID != proseOptionNo {
		t.Fatalf("confirm options = %+v", confirm.Options)
	}
	if o := confirm.Options[0]; o.Label != "Go ahead" || !o.Recommended || o.Consequence != "I'd rename the package." || confirm.Recommendation != proseOptionGoAhead {
		t.Errorf("go ahead = %+v, recommendation %q", o, confirm.Recommendation)
	}
	choice := proseQuestion(proseMatch{Prompt: "Which?", Rule: proseRuleHandoffPhrase, Shape: ProseShapeChoice,
		Options: []proseOption{{Label: "Retry the dial"}, {Label: "Replace the fake clock", Recommended: true}}})
	if len(choice.Options) != 2 || choice.Options[1].ID != "option_2" || !choice.Options[1].Recommended || choice.Options[0].Recommended || choice.Recommendation != "option_2" {
		t.Errorf("choice options = %+v, recommendation %q", choice.Options, choice.Recommendation)
	}
	open := proseQuestion(proseMatch{Prompt: "Which database?", Rule: proseRuleQuestionMark, Shape: ProseShapeOpen})
	if len(open.Options) != 1 || open.Options[0].ID != proseOptionYouDecide || open.Options[0].Label != "You decide" || open.Options[0].Recommended || open.Recommendation != "" {
		t.Errorf("open options = %+v, recommendation %q", open.Options, open.Recommendation)
	}
	for _, q := range []store.Question{confirm, choice, open} {
		if !q.AllowText || q.Source != store.QuestionSourceProse {
			t.Errorf("%s: allow_text %v source %s", q.Category, q.AllowText, q.Source)
		}
	}
	rule, shape, ok := ParseProseCategory(choice.Category)
	if !ok || rule != proseRuleHandoffPhrase || shape != ProseShapeChoice {
		t.Errorf("ParseProseCategory(%q) = %s, %s, %v", choice.Category, rule, shape, ok)
	}
	for _, c := range []string{"", "observed", "prose:", "prose:question_mark", "prose:question_mark:maybe", "prose:hunch:open"} {
		if _, _, ok := ParseProseCategory(c); ok {
			t.Errorf("ParseProseCategory(%q) is a prose category", c)
		}
	}
	if meta := dismissalMeta(store.Question{Category: confirm.Category}); meta["rule"] != proseRuleQuestionMark || meta["shape"] != ProseShapeConfirm {
		t.Errorf("dismissal meta = %v", meta)
	}
}

// The reply an answered prose question sends is Syre's own sentence for an option, the
// typed text, or both.
func TestProseReplyText(t *testing.T) {
	t.Parallel()
	withRec := proseQuestion(proseMatch{Shape: ProseShapeConfirm, Rule: proseRuleRecommendation, Recommendation: "I recommend we move the cache first."})
	plain := proseQuestion(proseMatch{Shape: ProseShapeConfirm, Rule: proseRuleQuestionMark})
	choice := proseQuestion(proseMatch{Shape: ProseShapeChoice, Rule: proseRuleQuestionMark, Options: []proseOption{{Label: "Option A: fast"}, {Label: "Option B: thorough"}}})
	open := proseQuestion(proseMatch{Shape: ProseShapeOpen, Rule: proseRuleQuestionMark})
	cases := []struct {
		name string
		q    store.Question
		in   AnswerInput
		want string
	}{
		{"go ahead", plain, AnswerInput{OptionID: proseOptionGoAhead}, "Yes, go ahead."},
		{"go ahead quotes the recommendation", withRec, AnswerInput{OptionID: proseOptionGoAhead}, "Yes, go ahead with what you recommended: “I recommend we move the cache first.”"},
		{"go ahead with a note", plain, AnswerInput{OptionID: proseOptionGoAhead, Text: " but skip the docs "}, "Yes, go ahead.\n\nbut skip the docs"},
		{"no", plain, AnswerInput{OptionID: proseOptionNo}, "No, don't do that. Wait for my next instruction."},
		{"no with what to do instead", plain, AnswerInput{OptionID: proseOptionNo, Text: "Revert the last commit instead."}, "No, don't do that.\n\nRevert the last commit instead."},
		{"a choice's option by id", choice, AnswerInput{OptionID: "option_2"}, "Go with: Option B: thorough"},
		{"a choice's option by number, with a note", choice, AnswerInput{OptionID: "1", Text: "and time it"}, "Go with: Option A: fast\n\nand time it"},
		{"typed text on a confirm", plain, AnswerInput{Text: "Wait until CI is green."}, "Wait until CI is green."},
		{"typed text on an open question", open, AnswerInput{Text: "Use the staging database."}, "Use the staging database."},
		{"you decide", open, AnswerInput{OptionID: proseOptionYouDecide}, "You decide: use your own judgement and continue."},
		{"you decide with a note", open, AnswerInput{OptionID: proseOptionYouDecide, Text: "Keep it short."}, "You decide: use your own judgement and continue.\n\nKeep it short."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := resolveAnswer(c.q, c.in)
			if err != nil {
				t.Fatal(err)
			}
			q := c.q
			q.Answer = a
			if got := proseAnswerMessage(q); got != c.want {
				t.Errorf("reply = %q, want %q", got, c.want)
			}
		})
	}
	q := plain
	q.Answer = &store.QuestionAnswer{OptionID: proseOptionGoAhead, Label: "Go ahead", Summary: "The agent confirmed the tests cover it."}
	if got, want := proseAnswerMessage(q), "Yes, go ahead.\n\n(Side conversation summary: The agent confirmed the tests cover it.)"; got != want {
		t.Errorf("reply with a summary = %q, want %q", got, want)
	}
}
