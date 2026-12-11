package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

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
			if out != "" {
				f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
				if err != nil {
					return err
				}
				if err := errors.Join(question.WriteProseCorpus(f, rows), f.Close()); err != nil {
					return fmt.Errorf("%s: %w", out, err)
				}
			}
			return question.SummarizeProseCorpus(question.FilterProseCorpus(rows, part)).Write(cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&dbPath, "db", "", "Copy of a hub database to read (never a running hub's file)")
	cmd.Flags().StringArrayVar(&claudeDirs, "claude-projects", nil, "Claude Code projects directory whose session transcripts to read (repeatable)")
	cmd.Flags().StringArrayVar(&codexDirs, "codex-sessions", nil, "Codex sessions directory whose rollouts to read (repeatable)")
	cmd.Flags().StringVar(&replay, "replay", "", "Saved corpus (JSONL) to run this build's detector over")
	cmd.Flags().BoolVar(&asSaved, "as-saved", false, "With --replay: measure the detections saved in the file instead of this build's")
	cmd.Flags().StringVar(&split, "split", string(question.CorpusSplitAll), "Part of the corpus to measure: all, tune or heldout")
	cmd.Flags().StringVar(&out, "out", "", "Write the corpus rows here as JSONL (private: keep it out of repositories)")
	return cmd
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
