package question

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/BryanSant/syre/internal/textutil"
)

// The prose-question detector (SYR-5X5NK): pure functions over the text of an agent's
// final message. It works in two steps. findProseCandidate applies the rules to the
// closing tail and names the sentence that asks, if one does. shapeProseCandidate then
// says what kind of answer it wants (ProseShape) and, for a confirm or a choice, what
// the one-click options are. docs/design/agent-chat.md, "Prose questions".

// ProseRule is the detector rule that found a prose question. It is kept on the question
// (proseCategory) so a dismissal says which rule guessed wrong.
type ProseRule string

const (
	// proseRuleQuestionMark: a sentence of the closing window ends with '?'.
	proseRuleQuestionMark ProseRule = "question_mark"
	// proseRuleHandoffPhrase: a closing sentence hands the turn to the user without a
	// '?' ("Let me know how…", "Say go and I'll…", "Your call.").
	proseRuleHandoffPhrase ProseRule = "handoff_phrase"
	// proseRuleRecommendation: the closing statement is a recommendation.
	proseRuleRecommendation ProseRule = "recommendation"
	// proseRuleNextStep: the closing statement names the next step and stops.
	proseRuleNextStep ProseRule = "next_step"
	// proseRuleClassifier: no rule matched; the classifier found the ask
	// (prose_classify.go).
	proseRuleClassifier ProseRule = "classifier"
)

// ProseShape is the kind of answer a prose question wants.
type ProseShape string

const (
	// ProseShapeConfirm: the agent proposes something and waits for a yes or no. The
	// question has the options "Go ahead" (recommended) and "No".
	ProseShapeConfirm ProseShape = "confirm"
	// ProseShapeChoice: the closing tail lists alternatives: one option each.
	ProseShapeChoice ProseShape = "choice"
	// ProseShapeMulti: the closing tail lists items of which any number may be picked:
	// one checkbox each. Only the classifier gives this shape.
	ProseShapeMulti ProseShape = "multi"
	// ProseShapeOpen: anything else: a typed answer, or "You decide" to hand it back.
	ProseShapeOpen ProseShape = "open"
)

// proseOption is one alternative of a choice.
type proseOption struct {
	Label       string
	Recommended bool
}

// proseMatch is a detected prose question.
type proseMatch struct {
	Prompt  string
	Context string
	Rule    ProseRule
	Shape   ProseShape
	// Recommendation is the agent's sentence a confirm's "Go ahead" agrees to, verbatim
	// ("" when none is identifiable).
	Recommendation string
	// Options are a choice's alternatives, or a multi's items.
	Options []proseOption
	// Ask is the whole sentence that asks (Prompt is it cleaned and clipped) and Tail
	// the closing tail it was found in: what the stakes are read from.
	Ask, Tail string
	// Source says who gave the match its shape; ModelStakes is the stakes the
	// classifier named ("" when it was not asked), which can only raise the code's.
	Source      ProseShapeSource
	ModelStakes ProseStakes
}

// stakes is the stakes of the question m becomes: elevated when the code's reading of
// the ask and its tail, or the classifier, says so. checkout is the directory the agent
// works in ("" when unknown).
func (m proseMatch) stakes(checkout string) ProseStakes {
	return raiseProseStakes(proseMatchStakes(m.Ask, m, m.Tail, checkout), m.ModelStakes)
}

const (
	prosePromptMax         = 240
	proseOptionLabelMax    = 120
	proseRecommendationMax = 300
	proseMinOptions        = 2
	proseMaxOptions        = 6
)

var (
	proseInlineCodeRe   = regexp.MustCompile("`[^`\n]+`")
	proseMarkdownLinkRe = regexp.MustCompile(`\[([^\]]+)\]\([^)\s]+(?:\s+"[^"]*")?\)`)
	proseURLRe          = regexp.MustCompile(`https?://\S+`)
	proseListLineRe     = regexp.MustCompile(`^\s*(?:[-*+•]|\d+[.)]|[A-Za-z][.)]|Option\s+[A-Za-z0-9]+[:.) -])\s+`)
	proseHeadingRe      = regexp.MustCompile(`^\s*#{1,6}\s+`)
	proseLeadMarkerRe   = regexp.MustCompile(`^\s*(?:[-*+•]|\d+[.)])\s+`)
	// proseSelfAnswerRe matches the start of a sentence that answers the question before it.
	proseSelfAnswerRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:yes|no|nope|yeah|yep|not\s+quite|not\s+really|not\s+exactly|not\s+at\s+all|mostly|partially|partly|only\s+partly|sort\s+of|kind\s+of|short\s+answer|in\s+short|because|it\s+turns\s+out|turns\s+out|the\s+answer|simple|simply\s+put|two\s+reasons|three\s+reasons|a\s+few\s+reasons|here(?:'s|’s|\s+is)\s+why|it\s+depends|probably|almost\s+certainly|absolutely|definitely|in\s+theory|technically)(?:\b|[.,:;!—-])`)
	// proseInvestigativeRe matches the opening of a question an agent asks itself while
	// explaining what it found ("Why was the test flaky?", "So what changed?").
	proseInvestigativeRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|and|but|ok(?:ay)?|now)[,:]?\s+)?(?:why|how\s+come|how\s+did|how\s+does|how\s+was|what\s+happened|what\s+went\s+wrong|what\s+caused|what\s+changed|what\s+does\s+(?:this|that|it)\s+mean|what(?:'s|’s|\s+is|\s+was)\s+(?:the|going)\s+(?:root\s+cause|cause|catch|problem|issue|fix|result|upshot|takeaway|difference|on)|where\s+did)\b`)
	proseWhyNotRe        = regexp.MustCompile(`(?i)\bwhy\s+(?:not|don(?:'|’)t\s+(?:we|i|you))\b`)
	proseSecondPersonRe  = regexp.MustCompile(`(?i)\byou(?:r|rs|'d|’d|'re|’re|'ll|’ll)?\b`)
	// proseAsideParaRe matches low-confidence closing aside paragraphs starting with
	// "Note:", "FYI:", "Aside:", "Side note:", or "P.S.:" (with optional markdown emphasis).
	proseAsideParaRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:note|fyi|aside|side\s+note|p\.?s\.?)[\s*_"'(\]]*[:—–-]`)
	// proseSoftClosingOfferRe matches polite optional closing offers like
	// "let me know if you'd like me to..." and "tell me if you want it changed" that
	// don't block the agent on a decision. An offer of more work raises no question in
	// any wording ("If you'd like, I can…", "I can… if you want"): on real transcripts
	// the user's next message took up one such offer in five.
	proseSoftClosingOfferRe = regexp.MustCompile(`(?i)\b(?:let me know|tell me|say) if (?:you(?:'d|’d| would) (?:like|prefer|rather)|you want|you need|you have any|there(?:'s|’s| is) anything|anything else)\b`)
	// proseSoftHandoffRe matches general "let me know ..." handoffs that should trigger
	// when open-ended/blocking ("Let me know how you'd like to proceed.") but not for
	// soft closing asides ("Note: ... let me know if you'd like me to...").
	proseSoftHandoffRe = regexp.MustCompile(`(?i)\blet me know (?:(if|whether)|how|which|what|when|before|once|your)\b`)

	// proseCourtesyRes match closers that ask nothing ("Does that make sense?",
	// "Anything else?", "Hope that helps!"): they never raise a question, and the
	// statement before one is still the closing statement.
	proseCourtesyRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:does|did|do|is|are|was)\s+)?(?:(?:that|this|it|all\s+(?:of\s+)?(?:that|this)|any\s+of\s+(?:that|this))\s+)?(?:all\s+)?(?:makes?\s+sense|help(?:s|ful)?|answers?\s+(?:your|the)\s+question|clear(?:\s+(?:enough|now))?|clarif(?:y|ies)(?:\s+things)?)(?:\s+(?:so\s+far|to\s+you|now|at\s+all))?\s*\?`),
		regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:is|was)\s+there\s+|do\s+you\s+need\s+|need\s+|want\s+|do\s+you\s+want\s+|can\s+i\s+help\s+(?:you\s+)?with\s+|would\s+you\s+like\s+)?(?:anything|something)\s+else\b[^?]{0,80}\?`),
		regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:do\s+you\s+have\s+|have\s+|got\s+)?any\s+(?:other\s+|further\s+|more\s+|follow[- ]up\s+)?questions\b[^?]{0,40}|questions)\?`),
		regexp.MustCompile(`(?i)^[^\pL\pN]*(?:i\s+)?hope\s+(?:that|this|it)\s+helps\b`),
		regexp.MustCompile(`(?i)\blet me know if (?:you (?:have|run into|hit)|there(?:'s|’s| is|'re|’re| are))\b.*\b(?:questions?|anything|issues?|problems?|concerns?)\b`),
	}

	// A handoff phrase and whether it waits for a go-ahead (confirm) or for something
	// to be said (open).
	proseHandoffs = []struct {
		re      *regexp.Regexp
		confirm bool
	}{
		// "Reply "agree" or change it.", "Tell me to go ahead and I'll start."
		{regexp.MustCompile(`(?i)(?:^[^\pL\pN]*|[,;:—–-]\s*|\b(?:please|just|simply|then|and|or|so)\s+)(?:reply|respond|answer)\s+["“'‘]\s*\pL`), true},
		{regexp.MustCompile(`(?i)\btell me to (?:go ahead|proceed|start|continue|go)\b`), true},
		{regexp.MustCompile(`(?i)\b(?:waits?|is waiting|are waiting|blocked|held) (?:for|on) your (?:confirmation|approval|go-ahead|go|ok|okay|sign-off|word|yes)\b`), true},
		// "…still needs your answer", not "the tickets that need your decision are unchanged".
		{regexp.MustCompile(`(?i)\bstill (?:needs?|waits? (?:for|on)|waiting (?:for|on)|awaits?|awaiting) your (?:answer|decision|input|call|choice|reply)\b`), false},
		{regexp.MustCompile(`(?i)\b(?:questions?|decisions?)\b[^.?!]{0,100}\b(?:is|are) still (?:open|pending|unanswered|waiting)\b`), false},
		{regexp.MustCompile(`(?i)(?:^[^\pL\pN]*|[;:—–-]\s*|\b(?:just|simply|please)\s+)say (?:which|what|whether|how)\b`), false},
		{regexp.MustCompile(`(?i)\bplease confirm\b`), true},
		{regexp.MustCompile(`(?i)\bconfirm (?:if|whether|before|that you(?:'d|’d| would)?)\b`), true},
		{regexp.MustCompile(`(?i)\bconfirm (?:how|which)\b`), false},
		{regexp.MustCompile(`(?i)\b(?:waiting|paused|holding|stopped) (?:for|on) your (?:confirmation|approval|go-ahead|ok|okay|sign-off)\b`), true},
		{regexp.MustCompile(`(?i)\b(?:waiting|paused|holding|stopped) (?:for|on) your (?:input|decision|reply|answer|response|feedback)\b`), false},
		{regexp.MustCompile(`(?i)\bawaiting your (?:confirmation|approval|go-ahead|ok|okay|sign-off)\b`), true},
		{regexp.MustCompile(`(?i)\bawaiting your (?:input|decision|reply|answer|response|feedback)\b`), false},
		{regexp.MustCompile(`(?i)\b(?:tell|advise) me (?:which|how|whether|what)\b`), false},
		// An instruction to the user, not what a server does ("the server will reply with 200").
		{regexp.MustCompile(`(?i)(?:^[^\pL\pN]*|[,;:—–-]\s*|\b(?:please|just|simply|then|and|or|so|you can|you could|feel free to)\s+)(?:reply|respond) with\b`), false},
		{regexp.MustCompile(`(?i)\bgive (?:me )?(?:the |a )?go-ahead\b`), true},
		{regexp.MustCompile(`(?i)\bgive (?:me )?(?:the|a) (?:word|nod|green light|thumbs[- ]up|signal)\b`), true},
		// "Say go and I'll…", "just say the word"; not "I'd say go with…" or "the docs say
		// the word…".
		{regexp.MustCompile(`(?i)(?:^[^\pL\pN]*|[,;:—–-]\s*|\b(?:just|simply|please|and|then|so|or|you)\s+)say (?:the word|go|yes|when)\b`), true},
		{regexp.MustCompile(`(?i)\bon your (?:go|word|signal|say-so|go-ahead|mark)\b`), true},
		{regexp.MustCompile(`(?i)\b(?:whenever you(?:'re|’re| are) ready|ready (?:to \w+(?: \w+){0,3} )?(?:when|whenever|once) you(?:'re|’re| are| say| give)\b)`), true},
		{regexp.MustCompile(`(?i)\blet me know and i(?:'ll|’ll| will| can)\b`), true},
		{regexp.MustCompile(`(?i)\bunless you (?:object|disagree|say otherwise|tell me otherwise|have (?:any )?objections|stop me)\b`), true},
		{regexp.MustCompile(`(?i)\byour call(?:\s*[.!,;:—–)-]|\s*$|\s+(?:on|which|whether|if|though|here)\b)`), false},
		{regexp.MustCompile(`(?i)\bup to you\b`), false},
	}
	proseTellMeIfRe = regexp.MustCompile(`(?i)\b(?:tell|advise) me if\b`)
	// proseBeforeIRe: "…before I push": a hold only in a sentence that asks for it.
	proseBeforeIRe = regexp.MustCompile(`(?i)\bbefore i (?:proceed|continue|run|push|force-push|merge|delete|deploy|commit|apply|ship|start|make (?:this|these|that|those) changes?)\b`)
	// proseBeforeICueRe: what makes a "before I…" sentence ask: an instruction to the
	// user, or the user's part in it. "Before I run it, I'll check the host is idle" and
	// "you get the numbers before I merge" say what the agent will do.
	proseBeforeICueRe = regexp.MustCompile(`(?i)(?:^[^\pL\pN]*|,\s*)(?:please|confirm|check|review|let me know|tell me|say|shout|flag|stop me|have a look|take a look)\b|\b(?:do|are|if|once|until|unless|whether) you\b|\byou(?:'d|’d)? (?:want|would like|can|could|should|might|may|need|approve|confirm|agree|check|review|verify|test|look|sign|decide)\b|\byour (?:ok|okay|go-ahead|approval|confirmation|sign-off|review|call|say-so|answer|decision)\b|\b(?:anything|ok|okay)\b`)
	proseHabitRe      = regexp.MustCompile(`(?i)\b(?:always|usually|never|typically|normally|generally|every time)\b`)
	// proseOnceYouRe: "…once you approve" and "with your approval": a hold only in a
	// sentence where the agent says what it will then do.
	proseOnceYouRe   = regexp.MustCompile(`(?i)\b(?:(?:once|when|as soon as|if) you (?:approve|confirm|sign off|agree|say (?:so|yes|go)|give (?:me )?the (?:ok|okay|green light|word))|if you(?:'re|’re| are) (?:happy|ok|okay|fine|good|comfortable) with (?:this|that|it|the|these|those)\b|if (?:that|this|it) (?:works for you|sounds (?:good|ok|okay|fine)|looks (?:good|ok|okay|fine)|is (?:ok|okay|fine|acceptable)(?: with you)?)|with your (?:approval|go-ahead|ok|okay|permission|blessing|sign-off))\b`)
	proseAgentWillRe = regexp.MustCompile(`(?i)\b(?:i(?:'ll|’ll| will| can)|ready to)\b`)

	// proseAffirmCueRe: the ask names the word that says yes ("Reply "agree" or change
	// it.", "Say the word, or tell me…"): a confirm, whatever else the sentence offers.
	proseAffirmCueRe = regexp.MustCompile(`(?i)\b(?:reply|respond|answer)\s+(?:with\s+)?["“'‘]\s*(?:agree|agreed|yes|y|go|go ahead|ok|okay|approve|approved|lgtm|confirm|confirmed)\s*["”'’]|\bsay (?:the word|go|yes)\b|\btell me to (?:go ahead|proceed|start|continue|go)\b`)
	// proseSelfSettleRe: the sentence after a question says the agent will find the
	// answer itself.
	proseSelfSettleRe = regexp.MustCompile(`(?i)^[^\pL\pN]*i(?:'ll|’ll| will|'m going to|’m going to| am going to) (?:settle|check|verify|find out|investigate|answer|confirm|test|measure|look into|dig into|figure)\b`)

	// proseRecommendRe matches the start of a sentence that states the agent's
	// recommendation ("I recommend…", "My recommendation:", "I'd go with…").
	proseRecommendRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|overall|in short|bottom line|given (?:that|this)|therefore|for now|on balance)[,:]?\s+)?(?:i(?:'d|’d| would)?(?: strongly| personally| still| also)? (?:recommend|suggest|propose|advise)\b|i(?:'d|’d| would) (?:go with|lean towards?|opt for|start with)\b|my (?:recommendation|suggestion|proposal|vote|pick|preference|advice)\b|(?:recommendation|suggestion|proposal|recommended(?: (?:approach|fix|path|option))?)[\s*_]*[:—–-])`)
	// proseAdviceToUserRe: a recommendation of something for the user to do is advice,
	// not a proposal that waits for a go-ahead.
	proseAdviceToUserRe = regexp.MustCompile(`(?i)\b(?:recommend|suggest|advise|propose)(?: that)? you\b`)
	// proseProposalRe matches a sentence in which the agent says what it would do: what
	// "Sound good?" right after it refers to.
	proseProposalRe = regexp.MustCompile(`(?i)\b(?:i(?:'d|’d| would|'ll|’ll| will| can| could| plan to| propose| intend to| want to)|i(?:'m|’m| am) going to|my plan is|the plan is|plan:|let(?:'s|’s)|we (?:could|should)|next step)\b`)
	proseNextStepRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|then|from here)[,:]?\s+)?(?:(?:(?:the|my|a (?:good|logical|natural|sensible))\s+)?(?:(?:proposed|suggested|logical|natural|obvious|recommended)\s+)?next step(?:\s+(?:would|could|might) be\b|\s+is to\b|[\s*_]*:)|next,? i(?:'d|’d| would| can| could)\b)`)

	// proseConfirmRes match a question that proposes something and wants a yes or no.
	proseConfirmRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:should (?:i|we)|shall (?:i|we)|want me to|(?:do|did) you want me to|would you like me to|ok(?:ay)? (?:to|if i)|mind if i|is it (?:ok|okay|fine|all right|alright) (?:to|if i)|good to (?:go|merge|ship|proceed))\b`),
		regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|also|and|ok(?:ay)?|great|then)[,:—–-]?\s+)?(?:can i|could i|may i|proceed|go ahead|continue|ship it|merge it|ready (?:for me )?to)\b`),
	}
	// proseAnaphoricRe matches a question that asks for a yes or no to what was just
	// said ("Sound good?", "Does that work for you?", "Should I proceed?").
	proseAnaphoricRe  = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|and|ok(?:ay)?)[,:]?\s+)?(?:(?:(?:does|do|would|will)\s+)?(?:(?:that|this|it|(?:the|this|that)\s+(?:plan|approach))\s+)?(?:sounds?|looks?|seems?)\s+(?:good|ok|okay|fine|reasonable)(?:\s+to\s+you)?|(?:does|would|will)\s+(?:that|this|it)\s+work(?:\s+for\s+you)?|(?:is|are)\s+(?:that|this|it|you)\s+(?:ok|okay|fine|acceptable|alright|all\s+right|good|happy)(?:\s+with\s+(?:you|that|this|it))?|ok|okay|agreed?|deal|good|(?:should|shall)\s+(?:i|we)\s+(?:proceed|go\s+ahead|continue|do\s+(?:that|so|it))(?:\s+with\s+(?:that|this|it))?|want\s+me\s+to\s+(?:proceed|go\s+ahead|continue|do\s+(?:that|so|it)))\s*\?[\s*_"')\]]*$`)
	proseWhQuestionRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|and|also|ok(?:ay)?|then)[,:]?\s+)?(?:what|which|how|where|when|who|whom|whose|why)\b`)
	// proseNextThanksRe: "Next, I'd like to thank…" proposes nothing.
	proseNextThanksRe = regexp.MustCompile(`(?i)\bnext,? i(?:'d|’d| would) like to (?:thank|say|note|mention|point out|add|highlight|flag)\b`)
	// proseOrRe: an "or" that offers alternatives ("or not" asks for a yes or no).
	proseOrRe    = regexp.MustCompile(`(?i)\bor\b`)
	proseOrNotRe = regexp.MustCompile(`(?i)\bor (?:not|no)\b`)

	// proseChooseCueRe: the ask is about picking one of several things.
	proseChooseCueRe = regexp.MustCompile(`(?i)\b(?:which|options?|pick|choose|prefer(?:ence|red)?|either|alternatives?|approach(?:es)?|your call|up to you|reply with|go with|select|one of)\b`)
	// prosePickUpRe: "pick it up" chooses nothing.
	prosePickUpRe = regexp.MustCompile(`(?i)\bpick(?:ing)? (?:\w+ ){0,2}up\b`)
	// proseItemMarkerRe is a list line's marker; its letter or number names the item.
	proseItemMarkerRe = regexp.MustCompile(`^\s*(?:[-*+•]|(\d{1,2}|[A-Za-z])[.)])\s+`)
	// proseItemNameRe is the name an item gives itself: "Option A …", or "A: …".
	proseItemNameRe = regexp.MustCompile(`(?i)^(?:(?:option|approach|choice|alternative)\s+([A-Za-z]|\d{1,2})\b|([A-Za-z]|\d{1,2})[:)]\s)`)
	// proseOptionSentenceRe is a sentence that states an option in running prose
	// ("Option A: patch the caller.").
	proseOptionSentenceRe = regexp.MustCompile(`(?i)^[^\pL\pN]*option\s+(?:[A-Za-z]|\d{1,2})[\s*_]*[:—–-]`)
	proseItemRecRe        = regexp.MustCompile(`(?i)\s*(?:[(\[]\s*recommend(?:ed)?\s*[)\]]|[-–—]\s*recommended\s*$)`)
	// prosePreferVerbRe finds where a sentence names what the agent prefers.
	prosePreferVerbRe = regexp.MustCompile(`(?i)\b(?:recommend(?:ation|ed)?|suggest(?:ion)?|go(?:ing)? with|lean(?:ing)? towards?|opt for|pick|vote|prefer(?:ence)?|choose)\b`)
	prosePreferKeyRe  = regexp.MustCompile(`(?i)\b(?:option|approach|choice|alternative)\s+\(?([A-Za-z]|\d{1,2})\b`)
	prosePreferBareRe = regexp.MustCompile(`^[\s:]*(?:is\s+|would\s+be\s+|for\s+)?\(?([A-HJ-Z]|\d{1,2})\)?(?:[\s.,;:!—–-]|$)`)

	// proseAltLeadRe is the lead-in of an "X or Y?" question; what follows it is the
	// alternatives.
	proseAltLeadRe = regexp.MustCompile(`(?i)^[^\pL\pN]*(?:(?:so|and|ok(?:ay)?)[,:]?\s+)?(?:should (?:i|we)|shall (?:i|we)|do you want(?: me to)?|would you (?:like|prefer|rather)(?: me to)?|want me to|do you prefer|should it be|which do you prefer[:,]?|which is better[:,]?)\s+`)
	// proseAltClauseRe: a side that starts like a clause is not a short alternative.
	proseAltClauseRe = regexp.MustCompile(`(?i)^(?:are|is|do|does|did|should|shall|can|could|would|will|not|no|something|anything|else|i|we|you|it|just|maybe|both|neither|whatever|if|when)\b`)
)

const (
	proseAltMaxWords     = 6
	proseBareAltMaxWords = 4
)

type prosePara struct {
	raw       string // original prose with code blocks & blockquotes removed (for display)
	scrubbed  string // inline code, URLs and link targets scrubbed (for matching)
	isList    bool
	isHeading bool
}

// proseSentence is one sentence of the closing tail.
type proseSentence struct {
	scrubbed string
	raw      string
	paraIdx  int // its paragraph, as an index into the tail
}

// proseCandidate is a closing sentence that a rule says asks the user something, with
// the closing tail it stands in: all a classifier needs to shape the question.
type proseCandidate struct {
	rule ProseRule
	tail []prosePara
	// sents are the tail's sentences; sents[at] is the one that asks.
	sents []proseSentence
	at    int
	// goAhead says the handoff phrase that matched waits for a go-ahead.
	goAhead bool
}

func (c proseCandidate) ask() proseSentence { return c.sents[c.at] }

// detectProseQuestion inspects the scrubbed closing tail of an assistant's final message
// and reports whether it appears to be asking the user for a decision, answer, or
// confirmation, and in what shape. The detection window stays tight on the closing tail
// so earlier rhetorical questions don't trigger, while the stored Context keeps the full
// final assistant message (tables, code blocks, links intact) so the user has everything
// needed to decide.
func detectProseQuestion(text string) (proseMatch, bool) {
	c, ok := findProseCandidate(text)
	if !ok {
		return proseMatch{}, false
	}
	// The one place a candidate gets its shape, prompt, recommendation and options: a
	// classifier that refines the deterministic reading replaces this call.
	return shapeProseCandidate(c, text), true
}

// findProseCandidate applies the rules to the closing tail of text.
func findProseCandidate(text string) (proseCandidate, bool) {
	paras := splitProseParagraphs(text)
	if len(paras) == 0 {
		return proseCandidate{}, false
	}

	// Build the closing tail: always include the last non-empty prose paragraph; walk back
	// up to 2 more paragraphs when the trailing block is a list (e.g. options after a
	// question) or a short aside/recommendation (e.g. "I think option A is safer.").
	const (
		maxTailParas = 3
		shortParaMax = 240
		maxTailChars = 900
	)
	start := len(paras) - 1
	totalChars := len(paras[start].scrubbed)
	for start > 0 && (len(paras)-start) < maxTailParas {
		cur := paras[start]
		prev := paras[start-1]
		if prev.isHeading {
			break
		}
		if !cur.isList && len(cur.scrubbed) > shortParaMax {
			break
		}
		if totalChars+len(prev.scrubbed) > maxTailChars {
			break
		}
		start--
		totalChars += len(prev.scrubbed)
	}
	tail := paras[start:]

	var sents []proseSentence
	hasList := false
	for i, p := range tail {
		hasList = hasList || p.isList
		if p.isHeading {
			continue
		}
		// Split once, on the raw text, and scrub each sentence: splitting the raw and the
		// scrubbed text apart pairs the wrong sentences once inline code holds a '?' or '.'.
		for _, r := range splitSentences(p.raw) {
			sents = append(sents, proseSentence{scrubbed: scrubProse(r), raw: r, paraIdx: i})
		}
	}
	// Closers that ask nothing are not the closing statement: what stands before them is.
	end := len(sents)
	for end > 0 && isCourtesyCloser(sents[end-1].scrubbed) {
		end--
	}
	if end == 0 {
		return proseCandidate{}, false
	}
	// Keep only the last ~4 sentences (or all sentences of a tail with a list) so early
	// rhetorical questions don't trigger.
	winStart := 0
	if !hasList && end > 4 {
		winStart = end - 4
	}
	found := func(rule ProseRule, at int, goAhead bool) (proseCandidate, bool) {
		return proseCandidate{rule: rule, tail: tail, sents: sents, at: at, goAhead: goAhead}, true
	}
	usable := func(i int) bool { return hasLetter(cleanPromptSentence(sents[i].raw)) }

	// Rule question_mark: a sentence in the closing window ends with a question mark
	// (ignoring trailing emphasis/quotes/brackets, mid-sentence parentheticals, markdown
	// headings, courtesy closers, questions the agent quotes, and rhetorical questions
	// the agent answers itself).
	for i := end - 1; i >= winStart; i-- {
		s := sents[i].scrubbed
		if !endsWithQuestionMark(s) || isCourtesyCloser(s) || isQuotedQuestion(s) || !usable(i) {
			continue
		}
		if i+1 < len(sents) && answersItself(s, sents[i+1].scrubbed) {
			continue
		}
		return found(proseRuleQuestionMark, i, false)
	}

	// Rule handoff_phrase: unmistakable handoff-without-'?' phrases in the last 2
	// sentences. Low-confidence soft closing asides ("Note:/FYI:/Aside:" or "let me know
	// if you'd like me to...") are ignored unless paired with an explicit blocker or
	// confirmation request.
	lastTwo := max(winStart, end-2)
	for i := end - 1; i >= lastTwo; i-- {
		if goAhead, ok := matchHandoff(sents[i].scrubbed, tail[sents[i].paraIdx].scrubbed); ok && usable(i) {
			return found(proseRuleHandoffPhrase, i, goAhead)
		}
	}

	// Rules recommendation and next_step: the closing statement itself proposes what to
	// do and the turn ends there.
	last := end - 1
	if !usable(last) || endsWithQuestionMark(sents[last].scrubbed) {
		return proseCandidate{}, false
	}
	switch s := sents[last].scrubbed; {
	case proseRecommendRe.MatchString(s) && !proseAdviceToUserRe.MatchString(s):
		return found(proseRuleRecommendation, last, true)
	case proseNextStepRe.MatchString(s) && !proseNextThanksRe.MatchString(s):
		return found(proseRuleNextStep, last, true)
	}
	return proseCandidate{}, false
}

// shapeProseCandidate is the deterministic reading of a candidate: its prompt, the kind
// of answer it wants, and what a confirm agrees to or a choice chooses from. fullText
// is the agent's full final message, preserved verbatim (Markdown intact) as Context.
func shapeProseCandidate(c proseCandidate, fullText string) proseMatch {
	prompt := textutil.Clip(cleanPromptSentence(c.ask().raw), prosePromptMax)
	m := proseMatch{
		Prompt: prompt, Context: proseFullContext(fullText, prompt), Rule: c.rule, Shape: ProseShapeOpen,
		Ask: c.ask().raw, Tail: proseTailText(c.tail), Source: ProseSourceDeterministic,
	}
	switch opts := proseChoiceOptions(c); {
	case len(opts) > 0:
		m.Shape, m.Options = ProseShapeChoice, opts
	case proseWantsGoAhead(c):
		m.Shape, m.Recommendation = ProseShapeConfirm, proseRecommendationOf(c)
	}
	return m
}

// isCourtesyCloser reports whether sentence s is a closer that asks nothing.
func isCourtesyCloser(s string) bool {
	for _, re := range proseCourtesyRes {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// isQuotedQuestion reports whether the '?' that ends s closes a quotation inside the
// sentence: a question the agent reports (`the installer prints "Overwrite?"`), not one
// it asks. A sentence that is a quotation as a whole is the agent's own.
func isQuotedQuestion(s string) bool {
	r := []rune(strings.TrimSpace(s))
	for len(r) > 0 && isTrailingPunct(r[len(r)-1]) && !isQuoteRune(r[len(r)-1]) {
		r = r[:len(r)-1]
	}
	if len(r) < 2 || !isQuoteRune(r[len(r)-1]) || r[len(r)-2] != '?' {
		return false
	}
	open := r[len(r)-1]
	switch open {
	case '”':
		open = '“'
	case '’':
		open = '‘'
	}
	for i := len(r) - 3; i >= 0; i-- {
		if r[i] == open {
			return hasLetter(string(r[:i]))
		}
	}
	return false
}

func isQuoteRune(r rune) bool {
	switch r {
	case '"', '\'', '”', '’':
		return true
	}
	return false
}

// answersItself reports whether question is rhetorical given next, the sentence after
// it: next starts like an answer, or the question is one an agent asks itself while
// explaining and next goes on to explain.
func answersItself(question, next string) bool {
	if proseSelfAnswerRe.MatchString(next) || proseSelfSettleRe.MatchString(next) {
		return true
	}
	return proseInvestigativeRe.MatchString(question) && !proseWhyNotRe.MatchString(question) &&
		!proseSecondPersonRe.MatchString(question) && !endsWithQuestionMark(next)
}

// matchHandoff reports whether sentence hands the turn to the user without a question
// mark, and whether it waits for a go-ahead. paragraph is the sentence's paragraph.
func matchHandoff(sentence, paragraph string) (goAhead, ok bool) {
	for _, h := range proseHandoffs {
		if h.re.MatchString(sentence) {
			return h.confirm, true
		}
	}
	// "Tell me if the build still fails" waits for word; "tell me if you want it
	// changed" is an offer.
	if proseTellMeIfRe.MatchString(sentence) && !proseSoftClosingOfferRe.MatchString(sentence) {
		return false, true
	}
	if proseBeforeIRe.MatchString(sentence) && proseBeforeICueRe.MatchString(sentence) && !proseHabitRe.MatchString(sentence) {
		return true, true
	}
	if proseOnceYouRe.MatchString(sentence) && proseAgentWillRe.MatchString(sentence) {
		return true, true
	}
	soft := proseSoftHandoffRe.FindStringSubmatch(sentence)
	if soft == nil || proseAsideParaRe.MatchString(paragraph) || proseSoftClosingOfferRe.MatchString(sentence) || isCourtesyCloser(sentence) {
		return false, false
	}
	// "Let me know if/whether…" wants a yes or no; "…how/which/what…" wants words.
	return soft[1] != "", true
}

// hasChooseCue reports whether s speaks of picking one of several things.
func hasChooseCue(s string) bool {
	return proseChooseCueRe.MatchString(prosePickUpRe.ReplaceAllString(s, " "))
}

// offersAlternatives reports whether s puts alternatives side by side with "or".
func offersAlternatives(s string) bool {
	return proseOrRe.MatchString(proseOrNotRe.ReplaceAllString(s, " "))
}

// proseAsksYesNo reports whether the ask itself wants a yes or no: a handoff that names
// the word that says yes, or a question that proposes something or points back at what
// was said, with no alternatives put side by side.
func proseAsksYesNo(c proseCandidate) bool {
	switch c.rule {
	case proseRuleHandoffPhrase:
		return proseAffirmCueRe.MatchString(c.ask().scrubbed)
	case proseRuleQuestionMark:
		return proseWantsGoAhead(c)
	case proseRuleRecommendation, proseRuleNextStep, proseRuleClassifier:
	}
	return false
}

// proseWantsGoAhead reports whether the candidate proposes something and waits for a
// yes or no.
func proseWantsGoAhead(c proseCandidate) bool {
	s := c.ask().scrubbed
	switch c.rule {
	case proseRuleRecommendation, proseRuleNextStep:
		return true
	case proseRuleHandoffPhrase:
		return proseAffirmCueRe.MatchString(s) || c.goAhead && !offersAlternatives(s)
	case proseRuleQuestionMark:
		if offersAlternatives(s) {
			return false
		}
		if proseAnaphoricRe.MatchString(s) {
			return true
		}
		// "How should we proceed?" wants words, not a yes.
		if proseWhQuestionRe.MatchString(s) {
			return false
		}
		for _, re := range proseConfirmRes {
			if re.MatchString(s) {
				return true
			}
		}
	case proseRuleClassifier:
	}
	return false
}

// proseRecommendationOf is the sentence a confirm's "Go ahead" agrees to, verbatim: the
// closing recommendation or next step itself; else the nearest sentence of the tail
// that states a recommendation; else, for a question that points back ("Sound good?"),
// the sentence right before it when that says what the agent would do. "" when none
// is identifiable.
func proseRecommendationOf(c proseCandidate) string {
	quote := func(s proseSentence) string {
		return textutil.Clip(cleanPromptSentence(s.raw), proseRecommendationMax)
	}
	switch c.rule {
	case proseRuleRecommendation, proseRuleNextStep:
		return quote(c.ask())
	case proseRuleQuestionMark, proseRuleHandoffPhrase, proseRuleClassifier:
	}
	states := func(i int) bool {
		s := c.sents[i].scrubbed
		return i != c.at && proseRecommendRe.MatchString(s) && !proseAdviceToUserRe.MatchString(s) && !endsWithQuestionMark(s)
	}
	for d := 1; d < len(c.sents); d++ {
		if i := c.at - d; i >= 0 && states(i) {
			return quote(c.sents[i])
		}
		if i := c.at + d; i < len(c.sents) && states(i) {
			return quote(c.sents[i])
		}
	}
	if c.rule == proseRuleQuestionMark && c.at > 0 && proseAnaphoricRe.MatchString(c.ask().scrubbed) {
		prev := c.sents[c.at-1]
		if !endsWithQuestionMark(prev.scrubbed) && !proseListLineRe.MatchString(prev.raw) && proseProposalRe.MatchString(prev.scrubbed) {
			return quote(prev)
		}
	}
	return ""
}

// proseItem is one line of a list in the closing tail.
type proseItem struct {
	label       string
	keys        []string // what names it: its marker ("a", "2") and its "Option X" name
	recommended bool
}

// proseChoiceOptions is the alternatives the candidate asks the user to choose from:
// the items of the list next to the ask when the ask is about choosing, else the two
// sides of a short "X or Y?" question. nil when it lists none reliably.
func proseChoiceOptions(c proseCandidate) []proseOption {
	ask := c.ask()
	// An ask for a yes or no that speaks of no choosing ("Agree?", "Want me to start?",
	// "Reply "agree" or change a letter.") has nothing to pick from: a list beside it is
	// what the yes agrees to.
	if proseAsksYesNo(c) && (c.rule == proseRuleHandoffPhrase || !hasChooseCue(ask.scrubbed)) {
		return nil
	}
	if items := proseListItems(c); len(items) >= proseMinOptions && len(items) <= proseMaxOptions {
		preferred := prosePreferredItem(c, items)
		named, marked := true, 0
		for _, it := range items {
			named = named && len(it.keys) > 0 && proseItemNameRe.MatchString(it.label)
			if it.recommended {
				marked++
			}
		}
		// A list is a list of alternatives when the ask is about choosing, the items are
		// named as options, or the agent says which one it prefers. A list of what was
		// done, followed by "Should I commit?", is not.
		if hasChooseCue(ask.scrubbed) || named || marked > 0 || preferred >= 0 {
			if marked > 1 || (marked == 1 && preferred >= 0 && !items[preferred].recommended) {
				// Two different recommendations: mark none.
				preferred, marked = -1, 0
				for i := range items {
					items[i].recommended = false
				}
			}
			opts := make([]proseOption, len(items))
			for i, it := range items {
				opts[i] = proseOption{Label: it.label, Recommended: it.recommended || i == preferred}
			}
			return opts
		}
	}
	if c.rule == proseRuleQuestionMark {
		return proseInlineAlternatives(ask.scrubbed)
	}
	return nil
}

// proseListItems is the items of the list paragraph nearest the ask in the tail (the
// ask's own paragraph first), top-level lines only.
func proseListItems(c proseCandidate) []proseItem {
	at := c.ask().paraIdx
	for _, d := range []int{0, 1, -1, 2, -2} {
		i := at + d
		if i < 0 || i >= len(c.tail) || !c.tail[i].isList {
			continue
		}
		var items []proseItem
		indent := -1
		for _, line := range strings.Split(c.tail[i].raw, "\n") {
			if !proseListLineRe.MatchString(line) {
				continue
			}
			lead := len(line) - len(strings.TrimLeft(line, " \t"))
			if indent < 0 {
				indent = lead
			}
			if lead > indent {
				continue // a nested item
			}
			// The ask itself may be a line of the list's paragraph.
			if d == 0 && strings.TrimSpace(line) == strings.TrimSpace(c.ask().raw) {
				continue
			}
			if it, ok := parseProseItem(line); ok {
				items = append(items, it)
			}
		}
		return items
	}
	// No list: options stated one per sentence ("Option A: …. Option B: ….").
	var items []proseItem
	for i, s := range c.sents {
		if i == c.at || !proseOptionSentenceRe.MatchString(s.scrubbed) {
			continue
		}
		if it, ok := parseProseItem(strings.TrimRight(cleanPromptSentence(s.raw), ".")); ok {
			items = append(items, it)
		}
	}
	return items
}

// parseProseItem reads a list line: its label is the line without the list marker,
// markdown emphasis and a "(recommended)" mark.
func parseProseItem(line string) (proseItem, bool) {
	var it proseItem
	rest := line
	if m := proseItemMarkerRe.FindStringSubmatch(line); m != nil {
		rest = line[len(m[0]):]
		if m[1] != "" {
			it.keys = append(it.keys, strings.ToLower(m[1]))
		}
	}
	rest = strings.NewReplacer("**", "", "__", "").Replace(rest)
	if proseItemRecRe.MatchString(rest) {
		it.recommended = true
		rest = proseItemRecRe.ReplaceAllString(rest, "")
	}
	rest = strings.TrimSpace(rest)
	if m := proseItemNameRe.FindStringSubmatch(rest); m != nil {
		it.keys = append(it.keys, strings.ToLower(m[1]+m[2]))
	}
	it.label = textutil.Clip(rest, proseOptionLabelMax)
	return it, hasLetter(it.label)
}

// prosePreferredItem is the index of the item a sentence of the tail says the agent
// prefers ("I'd go with B", "I recommend Option A", "my pick is SQLite"); -1 when no
// sentence names exactly one.
func prosePreferredItem(c proseCandidate, items []proseItem) int {
	found := -1
	for _, s := range c.sents {
		if proseListLineRe.MatchString(s.raw) {
			continue
		}
		loc := prosePreferVerbRe.FindStringIndex(s.scrubbed)
		if loc == nil {
			continue
		}
		after := s.scrubbed[loc[1]:]
		key := ""
		if m := prosePreferKeyRe.FindStringSubmatch(after); m != nil {
			key = strings.ToLower(m[1])
		} else if m := prosePreferBareRe.FindStringSubmatch(after); m != nil {
			key = strings.ToLower(m[1])
		}
		hit := -1
		for i, it := range items {
			byKey := key != "" && containsString(it.keys, key)
			byName := key == "" && len([]rune(it.label)) <= 40 && strings.Contains(strings.ToLower(after), strings.ToLower(it.label))
			if !byKey && !byName {
				continue
			}
			if hit >= 0 {
				return -1 // names more than one
			}
			hit = i
		}
		if hit < 0 {
			continue
		}
		if found >= 0 && found != hit {
			return -1
		}
		found = hit
	}
	return found
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// proseInlineAlternatives is the two sides of a short "X or Y?" question ("Should I
// rebase or merge?", "Tabs or spaces?"), verbatim; nil when the question is not
// plainly that.
func proseInlineAlternatives(question string) []proseOption {
	q := strings.TrimSpace(question)
	for len(q) > 0 && (isTrailingPunct(rune(q[len(q)-1])) || q[len(q)-1] == '?') {
		q = strings.TrimSpace(q[:len(q)-1])
	}
	maxWords := proseBareAltMaxWords
	if lead := proseAltLeadRe.FindString(q); lead != "" {
		q, maxWords = q[len(lead):], proseAltMaxWords
	}
	if strings.ContainsAny(q, ",;:?()") || proseOrNotRe.MatchString(q) {
		return nil
	}
	sides := proseOrRe.Split(q, -1)
	if len(sides) != 2 {
		return nil
	}
	opts := make([]proseOption, 0, 2)
	for i, side := range sides {
		side = strings.TrimSpace(side)
		if i == 0 {
			side = strings.TrimSpace(strings.TrimPrefix(side, "either "))
		} else if lead := proseAltLeadRe.FindString(side); lead != "" {
			side = strings.TrimSpace(side[len(lead):])
		}
		words := len(strings.Fields(side))
		if words == 0 || words > maxWords || !hasLetter(side) || proseAltClauseRe.MatchString(side) {
			return nil
		}
		opts = append(opts, proseOption{Label: side})
	}
	if strings.EqualFold(opts[0].Label, opts[1].Label) {
		return nil
	}
	return opts
}

// splitProseParagraphs strips fenced code blocks and blockquotes and splits the remaining
// text into non-empty paragraphs with scrubbed copies for matching.
func splitProseParagraphs(text string) []prosePara {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var paras []prosePara
	var cur []string
	var inFence string // "```" or "~~~"

	flush := func() {
		if len(cur) == 0 {
			return
		}
		raw := strings.TrimSpace(strings.Join(cur, "\n"))
		cur = cur[:0]
		if raw == "" {
			return
		}
		scrubbed := scrubProse(raw)
		if !hasLetter(scrubbed) {
			return
		}
		paras = append(paras, prosePara{
			raw:      raw,
			scrubbed: scrubbed,
			isList:   isListParagraph(raw),
		})
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inFence != "" {
			if strings.HasPrefix(trimmed, inFence) {
				inFence = ""
			}
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			flush()
			inFence = "```"
			continue
		}
		if strings.HasPrefix(trimmed, "~~~") {
			flush()
			inFence = "~~~"
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		// Skip blockquotes (quoted error output, user messages, or excerpts).
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		// Keep markdown headings in their own paragraph so section titles ending in '?'
		// (FAQ / Q&A headings) are never confused with questions posed to the user.
		if proseHeadingRe.MatchString(trimmed) {
			flush()
			scrubbed := scrubProse(trimmed)
			if hasLetter(scrubbed) {
				paras = append(paras, prosePara{
					raw:       trimmed,
					scrubbed:  scrubbed,
					isHeading: true,
				})
			}
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return paras
}

func scrubProse(s string) string {
	s = proseMarkdownLinkRe.ReplaceAllString(s, "$1")
	s = proseInlineCodeRe.ReplaceAllString(s, " ")
	s = proseURLRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isListParagraph(raw string) bool {
	lines := strings.Split(raw, "\n")
	listLines := 0
	nonEmpty := 0
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		nonEmpty++
		if proseListLineRe.MatchString(l) {
			listLines++
		}
	}
	return nonEmpty > 0 && listLines >= 1 && (listLines == nonEmpty || listLines >= 2)
}

// maskProse is s with what scrubProse drops (inline code, URLs, markdown links) masked
// rune for rune, newlines kept: the same positions, with no punctuation inside code or
// links to split a sentence on.
func maskProse(s string) string {
	mask := func(m string) string {
		return strings.Map(func(r rune) rune {
			if r == '\n' {
				return r
			}
			return 'x'
		}, m)
	}
	for _, re := range []*regexp.Regexp{proseMarkdownLinkRe, proseInlineCodeRe, proseURLRe} {
		s = re.ReplaceAllStringFunc(s, mask)
	}
	return s
}

// splitSentences breaks a paragraph into sentence-like chunks while preserving list lines
// and avoiding splits on common abbreviations or version numbers. Punctuation inside
// inline code, URLs and links does not end a sentence.
func splitSentences(p string) []string {
	var out []string
	maskLines := strings.Split(maskProse(p), "\n")
	for li, line := range strings.Split(p, "\n") {
		// Masked spans start and end on non-space, so trimming both keeps them aligned.
		masked := []rune(strings.TrimSpace(maskLines[li]))
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Split within a line on sentence-ending punctuation (. ! ?) followed by optional
		// closing quotes/brackets/emphasis and whitespace, deciding on the masked line and
		// cutting the raw one.
		raw := []rune(line)
		runes := masked
		start := 0
		parenDepth := 0
		for i := 0; i < len(runes); i++ {
			switch runes[i] {
			case '(':
				parenDepth++
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
			}
			if runes[i] != '?' && runes[i] != '!' && runes[i] != '.' {
				continue
			}
			// Ignore punctuation inside parentheses if more text follows inside the parens
			// (e.g. "I fixed the test (why did it fail? race condition) and checks pass.").
			if parenDepth > 0 {
				// Allow splitting only if the closing ')' comes right after this punctuation
				// and ends the sentence (handled once ')' closes).
				continue
			}
			if runes[i] == '.' && isNonSentencePeriod(runes, i) {
				continue
			}
			end := i + 1
			for end < len(runes) && isTrailingPunct(runes[end]) {
				end++
			}
			if end == len(runes) || unicode.IsSpace(runes[end]) {
				seg := strings.TrimSpace(string(raw[start:end]))
				if seg != "" {
					out = append(out, seg)
				}
				start = end
				i = end - 1
			}
		}
		if start < len(runes) {
			if seg := strings.TrimSpace(string(raw[start:])); seg != "" {
				out = append(out, seg)
			}
		}
	}
	return out
}

func isTrailingPunct(r rune) bool {
	switch r {
	case '*', '_', '~', ')', ']', '"', '\'', '”', '’':
		return true
	}
	return false
}

// isNonSentencePeriod reports whether the '.' at runes[i] is part of a decimal/version
// number, numbered list marker ("1. "), or short abbreviation ("e.g.", "i.e.", "vs.").
func isNonSentencePeriod(runes []rune, i int) bool {
	// Digit before and after: "1.2"
	if i > 0 && i+1 < len(runes) && unicode.IsDigit(runes[i-1]) && unicode.IsDigit(runes[i+1]) {
		return true
	}
	// Numbered list prefix at start of line: "1. "
	if i > 0 && unicode.IsDigit(runes[i-1]) {
		j := i - 1
		for j >= 0 && unicode.IsDigit(runes[j]) {
			j--
		}
		if j < 0 {
			return true
		}
	}
	// Ellipsis "..."
	if (i > 0 && runes[i-1] == '.') || (i+1 < len(runes) && runes[i+1] == '.') {
		return true
	}
	// Common short abbreviations: e.g., i.e., etc., vs., Mr., Dr.
	j := i - 1
	for j >= 0 && (unicode.IsLetter(runes[j]) || runes[j] == '.') {
		j--
	}
	word := strings.ToLower(string(runes[j+1 : i+1]))
	switch word {
	case "e.g.", "i.e.", "etc.", "vs.", "mr.", "mrs.", "ms.", "dr.", "st.", "no.", "fig.":
		return true
	}
	return false
}

func endsWithQuestionMark(s string) bool {
	t := strings.TrimSpace(s)
	for len(t) > 0 {
		r := []rune(t)
		last := r[len(r)-1]
		if isTrailingPunct(last) {
			t = strings.TrimSpace(string(r[:len(r)-1]))
			continue
		}
		return last == '?'
	}
	return false
}

func cleanPromptSentence(s string) string {
	s = strings.TrimSpace(s)
	s = proseHeadingRe.ReplaceAllString(s, "")
	s = proseLeadMarkerRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	// Strip outer wrapping markdown emphasis like "**Should I continue?**".
	for _, wrap := range []string{"**", "__", "*", "_"} {
		if strings.HasPrefix(s, wrap) && strings.HasSuffix(s, wrap) && len(s) > 2*len(wrap) {
			s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, wrap), wrap))
		}
	}
	return strings.TrimSpace(s)
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// proseTailText is the closing tail as text.
func proseTailText(tail []prosePara) string {
	parts := make([]string, 0, len(tail))
	for _, p := range tail {
		if p.raw != "" {
			parts = append(parts, p.raw)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// proseMaxContextRunes caps the verbatim final assistant message kept on a question.
const proseMaxContextRunes = 16000

// proseFullContext keeps the agent's full final assistant message (Markdown tables, code
// blocks, quotes and links intact) when it adds information beyond the single extracted
// prompt sentence, capped from the start on a line boundary.
func proseFullContext(fullText, prompt string) string {
	full := strings.TrimSpace(strings.ReplaceAll(fullText, "\r\n", "\n"))
	if full == "" || textutil.Clip(cleanPromptSentence(full), prosePromptMax) == textutil.Clip(prompt, prosePromptMax) {
		return ""
	}
	if r := []rune(full); len(r) > proseMaxContextRunes {
		tail := string(r[len(r)-proseMaxContextRunes:])
		if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)-1 {
			tail = tail[nl+1:]
		}
		return "…\n" + strings.TrimSpace(tail)
	}
	return full
}
