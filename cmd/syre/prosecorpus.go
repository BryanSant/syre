package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/BryanSant/syre/internal/executil"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/question"
	"github.com/BryanSant/syre/internal/store/sqlite"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/worker/observe"
)

// newProseCorpusCmd is the hidden development command that measures the prose-question
// detector against a hub's history or agents' own session transcripts
// (docs/design/agent-chat.md, "Measuring the prose detector"). It reads a copy of a hub
// database, never a Syre home, and transcripts in place, read-only.
func newProseCorpusCmd() *cobra.Command {
	var (
		dbPath, out, replay, split string
		claudeDirs, codexDirs      []string
		asSaved                    bool
		classify                   corpusClassifyFlags
	)
	cmd := &cobra.Command{
		Use:    "prose-corpus",
		Short:  "Measure the prose-question detector against a hub database copy or agents' transcripts",
		Hidden: true,
		Long: "Measure the prose-question detector offline.\n\n" +
			"--db reads a COPY of a hub database (opened read-only; a database inside a Syre home\n" +
			"is refused): every agent-chat turn that ended normally becomes a row with the closing\n" +
			"tail of its final answer, what the detector says of it, and a weak label from what\n" +
			"happened next.\n\n" +
			"--claude-projects (Claude Code's projects directory, e.g. ~/.claude/projects) and\n" +
			"--codex-sessions (Codex's, e.g. ~/.codex/sessions) read the agents' own session\n" +
			"transcripts in place, read-only; both repeat. Every main-chain turn that ended with a\n" +
			"final message is a row, labelled by the user's next prompt: an answer (yes, no, a pick)\n" +
			"says the turn asked, a long new prompt that it did not.\n\n" +
			"--out saves the rows as JSONL; they hold private chat text, so keep the file out of\n" +
			"any repository.\n\n" +
			"--replay runs this build's detector over a saved corpus instead, so numbers before and\n" +
			"after a detector change come from the same rows (--out then saves the re-detected rows);\n" +
			"with --as-saved the file's own detections are measured, e.g. those of an older build.\n\n" +
			"--split measures one part of the corpus: tune (70% of the files, by a hash of each\n" +
			"file's path) to change rules on, heldout (the rest) to check a change generalizes.\n\n" +
			"--classify-cmd runs the classifier pipeline the hub runs (the pre-filter, the prompt, the\n" +
			"model call, the validation, the merge with the detector's reading) over the rows of\n" +
			"the split, and prints the numbers before and after it. The model call is the command\n" +
			"given: it gets the prompt on stdin and prints the model's answer on stdout (e.g.\n" +
			"\"claude -p --model haiku\"); no hub is needed. --classify-max caps the rows sent to the\n" +
			"model, --classify-cache keeps the answers so a re-run costs nothing, and --out then\n" +
			"saves the split's rows with what the classifier did to each.\n\n" +
			"The labels are weak: read a sample by hand before trusting the numbers.",
		Args: cobra.NoArgs,
		// Touches no home: it reads the files it is given.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			build := dbPath != "" || len(claudeDirs) > 0 || len(codexDirs) > 0
			if build == (replay != "") {
				return errors.New("give --db <copy of syre.db>, --claude-projects <dir> or --codex-sessions <dir>, or else --replay <corpus.jsonl>")
			}
			if asSaved && replay == "" {
				return errors.New("--as-saved goes with --replay")
			}
			part := question.CorpusSplit(split)
			switch part {
			case question.CorpusSplitAll, question.CorpusSplitTune, question.CorpusSplitHeldOut:
			default:
				return fmt.Errorf("--split %q: want all, tune or heldout", split)
			}
			var rows []question.CorpusRow
			if replay != "" {
				f, err := os.Open(replay)
				if err != nil {
					return err
				}
				rows, err = question.ReadProseCorpus(f)
				_ = f.Close() // read only
				if err != nil {
					return fmt.Errorf("%s: %w", replay, err)
				}
				if !asSaved {
					question.ReplayProseCorpus(rows)
				}
			}
			if dbPath != "" {
				if err := refuseHomeDatabase(dbPath); err != nil {
					return err
				}
				db, err := sqlite.OpenReadOnly(cmd.Context(), dbPath)
				if err != nil {
					return err
				}
				rows, err = question.BuildProseCorpus(cmd.Context(), db)
				_ = db.Close() // read only
				if err != nil {
					return err
				}
			}
			if len(claudeDirs) > 0 || len(codexDirs) > 0 {
				more, err := transcriptCorpus(claudeDirs, codexDirs)
				if err != nil {
					return err
				}
				rows = append(rows, more...)
			}
			save := func(rows []question.CorpusRow) error {
				if out == "" {
					return nil
				}
				f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
				if err != nil {
					return err
				}
				if err := errors.Join(question.WriteProseCorpus(f, rows), f.Close()); err != nil {
					return fmt.Errorf("%s: %w", out, err)
				}
				return nil
			}
			w := cmd.OutOrStdout()
			if classify.cmd == "" {
				if err := save(rows); err != nil {
					return err
				}
				return question.SummarizeProseCorpus(question.FilterProseCorpus(rows, part)).Write(w)
			}
			if asSaved {
				return errors.New("--classify-cmd runs this build's pipeline: it does not go with --as-saved")
			}
			rows = question.FilterProseCorpus(rows, part)
			call, stats, err := classify.modelCall()
			if err != nil {
				return err
			}
			question.ClassifyProseCorpus(cmd.Context(), rows, question.CorpusClassifyOptions{
				Call: call, MaxCalls: classify.max, Parallel: classify.parallel,
				Progress: func(done, total int) {
					if done%10 == 0 || done == total {
						fmt.Fprintf(cmd.ErrOrStderr(), "classified %d of %d\n", done, total)
					}
				},
			})
			if err := save(rows); err != nil {
				return err
			}
			fmt.Fprintln(w, "== the detector alone ==")
			if err := question.SummarizeProseCorpus(rows).Write(w); err != nil {
				return err
			}
			fmt.Fprintln(w, "\n== with the classifier ==")
			if err := question.SummarizeProseCorpus(question.AfterClassifier(rows)).Write(w); err != nil {
				return err
			}
			fmt.Fprintln(w)
			if err := question.SummarizeProseClassifier(rows).Write(w); err != nil {
				return err
			}
			made, cached := stats()
			fmt.Fprintf(w, "model calls made: %d (%d more answered from the cache)\n", made, cached)
			return nil
		},
	}
	cmd.Flags().StringVar(&classify.cmd, "classify-cmd", "", "Run the classifier pipeline with this command as the model call (prompt on stdin, answer on stdout)")
	cmd.Flags().IntVar(&classify.max, "classify-max", 300, "With --classify-cmd: most rows sent to the model (0: no cap)")
	cmd.Flags().IntVar(&classify.parallel, "classify-parallel", 4, "With --classify-cmd: model calls that run at once")
	cmd.Flags().StringVar(&classify.cache, "classify-cache", "", "With --classify-cmd: file that keeps the model's answers by prompt (private: keep it out of repositories)")
	cmd.Flags().DurationVar(&classify.timeout, "classify-timeout", 2*time.Minute, "With --classify-cmd: longest one model call may take")
	cmd.Flags().StringVar(&dbPath, "db", "", "Copy of a hub database to read (never a running hub's file)")
	cmd.Flags().StringArrayVar(&claudeDirs, "claude-projects", nil, "Claude Code projects directory whose session transcripts to read (repeatable)")
	cmd.Flags().StringArrayVar(&codexDirs, "codex-sessions", nil, "Codex sessions directory whose rollouts to read (repeatable)")
	cmd.Flags().StringVar(&replay, "replay", "", "Saved corpus (JSONL) to run this build's detector over")
	cmd.Flags().BoolVar(&asSaved, "as-saved", false, "With --replay: measure the detections saved in the file instead of this build's")
	cmd.Flags().StringVar(&split, "split", string(question.CorpusSplitAll), "Part of the corpus to measure: all, tune or heldout")
	cmd.Flags().StringVar(&out, "out", "", "Write the corpus rows here as JSONL (private: keep it out of repositories)")
	return cmd
}

// corpusClassifyFlags are the --classify-* flags.
type corpusClassifyFlags struct {
	cmd, cache    string
	max, parallel int
	timeout       time.Duration
}

// corpusCachedAnswer is one line of the --classify-cache file.
type corpusCachedAnswer struct {
	Prompt string `json:"prompt"` // a hash of the system and user prompt
	Raw    string `json:"raw"`
	Millis int64  `json:"millis"`
}

// modelCall is the model call the flags name: the command, run once per prompt with the
// system prompt and the user message on stdin, behind the answer cache. stats reports
// how many calls ran the command and how many the cache answered.
func (f corpusClassifyFlags) modelCall() (call question.CorpusModelCall, stats func() (made, cached int), err error) {
	argv := strings.Fields(f.cmd)
	if len(argv) == 0 {
		return nil, nil, errors.New("--classify-cmd is empty")
	}
	var (
		mu           sync.Mutex
		answers      = map[string]corpusCachedAnswer{}
		nMade, nHits int
		cacheFile    *os.File
	)
	if f.cache != "" {
		if b, err := os.ReadFile(f.cache); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				var a corpusCachedAnswer
				if strings.TrimSpace(line) != "" && json.Unmarshal([]byte(line), &a) == nil {
					answers[a.Prompt] = a
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		if cacheFile, err = os.OpenFile(f.cache, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err != nil {
			return nil, nil, err
		}
	}
	call = func(ctx context.Context, system, user string) (string, time.Duration, error) {
		sum := sha256.Sum256([]byte(system + "\x00" + user))
		key := hex.EncodeToString(sum[:])
		mu.Lock()
		a, hit := answers[key]
		if hit {
			nHits++
		}
		mu.Unlock()
		if hit {
			return a.Raw, time.Duration(a.Millis) * time.Millisecond, nil
		}
		cctx, cancel := context.WithTimeout(ctx, f.timeout)
		defer cancel()
		c := executil.CommandContext(cctx, argv[0], argv[1:]...)
		c.Stdin = strings.NewReader(system + "\n\n" + user)
		var stderr strings.Builder
		c.Stderr = &stderr
		start := time.Now()
		outb, err := c.Output()
		took := time.Since(start)
		mu.Lock()
		defer mu.Unlock()
		nMade++
		if err != nil {
			return "", took, fmt.Errorf("%s: %w: %s", argv[0], err, strings.TrimSpace(stderr.String()))
		}
		a = corpusCachedAnswer{Prompt: key, Raw: string(outb), Millis: took.Milliseconds()}
		answers[key] = a
		if cacheFile != nil {
			if line, err := json.Marshal(a); err == nil {
				_, _ = cacheFile.Write(append(line, '\n')) // a lost line only costs a repeated call
			}
		}
		return a.Raw, took, nil
	}
	return call, func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return nMade, nHits
	}, nil
}

// transcriptCorpus is the corpus rows of the session transcripts under Claude Code's
// projects directories (<dir>/<project>/<session>.jsonl: a session's sub-agents, in a
// directory beside it, are not read) and Codex's sessions directories (rollout-*.jsonl at
// any depth). Files are read whole, read-only, in path order; a turn copied into a later
// file (a resumed session) counts once.
func transcriptCorpus(claudeDirs, codexDirs []string) ([]question.CorpusRow, error) {
	type source struct {
		agent, path string
		events      func(sessionID string, lines []byte) []protocol.AgentChatEvent
	}
	var sources []source
	for _, dir := range claudeDirs {
		paths, err := filepath.Glob(filepath.Join(dir, "*", "*.jsonl"))
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("%s: no <project>/<session>.jsonl transcripts", dir)
		}
		for _, p := range paths {
			sources = append(sources, source{agent: "claude", path: p, events: observe.ClaudeEvents})
		}
	}
	for _, dir := range codexDirs {
		n := len(sources)
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if name := d.Name(); !d.IsDir() && strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") {
				sources = append(sources, source{agent: "codex", path: p, events: observe.CodexEvents})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(sources) == n {
			return nil, fmt.Errorf("%s: no rollout-*.jsonl files", dir)
		}
	}
	slices.SortFunc(sources, func(a, b source) int { return strings.Compare(a.path, b.path) })
	var rows []question.CorpusRow
	seen := map[string]bool{}
	for _, src := range sources {
		lines, err := os.ReadFile(src.path)
		if err != nil {
			return nil, err
		}
		abs, err := filepath.Abs(src.path)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(filepath.ToSlash(abs)))
		file := hex.EncodeToString(sum[:8])
		session := strings.TrimSuffix(filepath.Base(src.path), ".jsonl")
		for _, r := range question.TranscriptCorpusRows(src.events(session, lines)) {
			if r.TurnID != "" {
				if seen[r.TurnID] {
					continue
				}
				seen[r.TurnID] = true
			}
			r.Agent, r.File = src.agent, file
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// refuseHomeDatabase is an error when path lies inside the Syre home: a hub may have
// that database open, and the corpus is read from a copy.
func refuseHomeDatabase(path string) error {
	home, err := syrehome.ConfigDir()
	if err != nil {
		return nil //nolint:nilerr // no Syre home is known, so path is in none
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(home, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil //nolint:nilerr // on another volume: outside the home
	}
	return fmt.Errorf("%s is inside the Syre home %s: copy the database elsewhere and read the copy", path, home)
}
