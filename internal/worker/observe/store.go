package observe

// Store is the on-disk format a session is kept in: which agent's store, and for an
// agent with more than one (grok 1.0 and 2.0), which. Each source names the store of
// every session it reports (Session.Store); testdata/interrupt/manifest.json records an
// interrupt in each.
type Store string

const (
	StoreClaude      Store = "claude"       // projects/<cwd>/<id>.jsonl, and sessions/<pid>.json
	StoreCodex       Store = "codex"        // a rollout
	StoreGrokUpdates Store = "grok-updates" // grok 1.0's sessions/<cwd>/<id>/updates.jsonl
	StoreGrokHost    Store = "grok-host"    // grok 2.0's agent-host/sessions/<id>/
	StoreCopilot     Store = "copilot"      // session-state/<id>/events.jsonl
	StoreAgy         Store = "agy"          // conversations/<id>.db and the summary row
	StoreMuse        Store = "muse"         // sessions/<id>/session.jsonl
	StorePi          Store = "pi"           // sessions/<cwd>/<time>_<id>.jsonl
	StoreOpencode    Store = "opencode"     // opencode.db
	StoreKiro        Store = "kiro"         // sessions/<hash>/sess_<id>/
)

// Stores lists every store (the interrupt recordings' test walks it).
var Stores = []Store{StoreClaude, StoreCodex, StoreGrokUpdates, StoreGrokHost, StoreCopilot, StoreAgy,
	StoreMuse, StorePi, StoreOpencode, StoreKiro}

// InterruptTrace says what a store holds after the user interrupts a turn (Ctrl-C or
// Esc, while the model thinks, mid-reply or mid-tool), as its recordings in
// testdata/interrupt show.
type InterruptTrace int

const (
	// InterruptsUnrecorded (the zero value): some interrupt writes nothing to the
	// records (claude's Esc while it thinks, grok 2.0's Ctrl-C, agy's Esc mid-tool). Such
	// an agent publishes its status, which ends the turn; a working status derived from
	// its records alone is ended by the daemon's inferred-idle net once the agent is
	// clearly quiet.
	InterruptsUnrecorded InterruptTrace = iota
	// InterruptsRecorded: every interrupt writes the end of its turn to the records. A
	// turn the records leave open is still running, however long the model takes to
	// answer: only an end in the records, or the process exiting, ends it.
	InterruptsRecorded
)

// Interrupts is what the store holds after an interrupt. A session whose source named
// no store is treated as unrecorded, so the inferred-idle net still covers it.
func (s Store) Interrupts() InterruptTrace {
	switch s {
	case StoreCodex, StoreGrokUpdates, StoreCopilot, StoreMuse, StorePi, StoreOpencode, StoreKiro:
		return InterruptsRecorded
	case StoreClaude, StoreGrokHost, StoreAgy:
		return InterruptsUnrecorded
	}
	return InterruptsUnrecorded
}

// SQLite reports whether the store is a SQLite database, whose changes show in its WAL
// as well as its file (sqliteStamp).
func (s Store) SQLite() bool {
	switch s {
	case StoreAgy, StoreOpencode, StoreGrokHost:
		return true
	case StoreClaude, StoreCodex, StoreGrokUpdates, StoreCopilot, StoreMuse, StorePi, StoreKiro:
		return false
	}
	return false
}
