package observe

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// copilotTodos is the todo list a Copilot session keeps in its sql tool's `todos`
// table. The agent edits it with INSERT / UPDATE / DELETE statements, so the plan is
// rebuilt by replaying them. A call's query is held in pending from its start until
// tool.execution_complete says it succeeded. The caller serializes access.
type copilotTodos struct {
	items   []copilotTodo
	pending *lru[string, string] // tool call id → its sql query
}

type copilotTodo struct{ id, title, status string }

// start remembers a sql call that touches the todos table.
func (t *copilotTodos) start(callID, name string, args []byte) {
	if name != "sql" {
		return
	}
	q := sqlQueryArg(args)
	if !strings.Contains(strings.ToLower(q), "todos") {
		return
	}
	if t.pending == nil {
		t.pending = newLRU[string, string](256)
	}
	t.pending.put(callID, q)
}

// done applies the call's statements when it succeeded and returns the plan when it
// changed (nil otherwise).
func (t *copilotTodos) done(callID string, ok bool) []protocol.AgentPlanItem {
	q, found := t.pending.get(callID)
	if !found {
		return nil
	}
	t.pending.delete(callID)
	if !ok {
		return nil
	}
	before := t.plan()
	for _, stmt := range sqlStatements(q) {
		t.apply(stmt)
	}
	after := t.plan()
	if len(after) == 0 || planEqual(before, after) {
		return nil
	}
	return after
}

func (t *copilotTodos) plan() []protocol.AgentPlanItem {
	var out []protocol.AgentPlanItem
	for _, it := range t.items {
		if p, ok := planItem(cmp.Or(it.title, it.id), it.status); ok {
			out = append(out, p)
		}
	}
	return out
}

func planEqual(a, b []protocol.AgentPlanItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// apply replays one statement on the list; anything it does not understand is ignored.
func (t *copilotTodos) apply(stmt string) {
	toks := sqlTokens(stmt)
	if len(toks) < 3 {
		return
	}
	switch strings.ToLower(toks[0].s) {
	case "insert":
		t.insert(toks)
	case "update":
		if sqlIs(toks[1], "todos") {
			t.update(toks)
		}
	case "delete":
		if sqlIs(toks[1], "from") && sqlIs(toks[2], "todos") {
			match := sqlWhere(toks[3:])
			var keep []copilotTodo
			for _, it := range t.items {
				if !match(it) {
					keep = append(keep, it)
				}
			}
			t.items = keep
		}
	}
}

// sqlList reads a parenthesised, comma-separated list starting at toks[i] ("(") and
// returns its values and the index after ")".
func sqlList(toks []sqlTok, i int) ([]string, int) {
	var vals []string
	i++
	for i < len(toks) && (toks[i].str || toks[i].s != ")") {
		if toks[i].str || toks[i].s != "," {
			vals = append(vals, toks[i].s)
		}
		i++
	}
	return vals, i + 1
}

func sqlOpen(toks []sqlTok, i int) bool { return i < len(toks) && !toks[i].str && toks[i].s == "(" }

// insert handles INSERT [OR REPLACE] INTO todos (cols) VALUES (...), (...).
func (t *copilotTodos) insert(toks []sqlTok) {
	i := 1
	for i < len(toks) && !sqlIs(toks[i], "into") {
		i++
	}
	if i+1 >= len(toks) || !sqlIs(toks[i+1], "todos") {
		return
	}
	i += 2
	var cols []string
	if sqlOpen(toks, i) {
		cols, i = sqlList(toks, i)
	}
	if i >= len(toks) || !sqlIs(toks[i], "values") {
		return
	}
	i++
	for i < len(toks) {
		if !sqlOpen(toks, i) {
			i++
			continue
		}
		var vals []string
		vals, i = sqlList(toks, i)
		it := copilotTodo{status: "pending"}
		for n, c := range cols {
			if n >= len(vals) {
				break
			}
			switch strings.ToLower(c) {
			case "id":
				it.id = vals[n]
			case "title":
				it.title = vals[n]
			case "status":
				it.status = vals[n]
			}
		}
		if it.id == "" && it.title == "" {
			continue
		}
		replaced := false
		for k := range t.items {
			if it.id != "" && t.items[k].id == it.id {
				t.items[k], replaced = it, true
			}
		}
		if !replaced {
			t.items = append(t.items, it)
		}
	}
}

// update handles UPDATE todos SET status = '...' [, title = '...'] [WHERE ...].
func (t *copilotTodos) update(toks []sqlTok) {
	i := 2
	if i >= len(toks) || !sqlIs(toks[i], "set") {
		return
	}
	i++
	set := map[string]string{}
	for i+2 < len(toks) && !toks[i+1].str && toks[i+1].s == "=" {
		set[strings.ToLower(toks[i].s)] = toks[i+2].s
		i += 3
		if i < len(toks) && !toks[i].str && toks[i].s == "," {
			i++
		}
	}
	match := sqlWhere(toks[i:])
	for k := range t.items {
		if !match(t.items[k]) {
			continue
		}
		if v, ok := set["status"]; ok {
			t.items[k].status = v
		}
		if v, ok := set["title"]; ok {
			t.items[k].title = v
		}
	}
}

// sqlWhere compiles a trailing WHERE clause of the forms the agent writes: col = 'x',
// col IN ('x', 'y'), also != / <> / NOT IN, joined by AND or by OR (not mixed).
// No clause matches every row; one it cannot read matches none.
func sqlWhere(toks []sqlTok) func(copilotTodo) bool {
	none := func(copilotTodo) bool { return false }
	if len(toks) == 0 {
		return func(copilotTodo) bool { return true }
	}
	if !sqlIs(toks[0], "where") {
		return none
	}
	toks = toks[1:]
	type cond struct {
		col  string
		vals []string
		neg  bool
	}
	var conds []cond
	var or bool
	for i := 0; i < len(toks); {
		if i+1 >= len(toks) || toks[i].str {
			return none
		}
		c := cond{col: strings.ToLower(toks[i].s)}
		op := strings.ToLower(toks[i+1].s)
		i += 2
		switch {
		case toks[i-1].str:
			return none
		case op == "=" || op == "!=" || op == "<>":
			if i >= len(toks) {
				return none
			}
			c.neg = op != "="
			c.vals = []string{toks[i].s}
			i++
		case op == "in" || op == "not":
			if op == "not" {
				c.neg = true
				i++ // IN
			}
			if !sqlOpen(toks, i) {
				return none
			}
			c.vals, i = sqlList(toks, i)
		default:
			return none
		}
		conds = append(conds, c)
		if i < len(toks) {
			switch {
			case sqlIs(toks[i], "and"):
			case sqlIs(toks[i], "or"):
				or = true
			default:
				return none
			}
			i++
		}
	}
	return func(it copilotTodo) bool {
		for _, c := range conds {
			var v string
			switch c.col {
			case "id":
				v = it.id
			case "status":
				v = it.status
			case "title":
				v = it.title
			default:
				return false
			}
			in := false
			for _, x := range c.vals {
				in = in || x == v
			}
			hit := in != c.neg
			if or && hit {
				return true
			}
			if !or && !hit {
				return false
			}
		}
		return !or
	}
}

// sqlTok is a token of a statement: a quoted string (str, quotes removed), a word or
// number, or one punctuation character.
type sqlTok struct {
	s   string
	str bool
}

func sqlIs(t sqlTok, word string) bool { return !t.str && strings.EqualFold(t.s, word) }

// sqlTokens splits one statement into tokens.
func sqlTokens(q string) []sqlTok {
	var out []sqlTok
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'' || c == '"':
			var b strings.Builder
			i++
			for i < len(q) {
				if q[i] == c {
					if i+1 < len(q) && q[i+1] == c {
						b.WriteByte(c)
						i += 2
						continue
					}
					break
				}
				b.WriteByte(q[i])
				i++
			}
			i++
			out = append(out, sqlTok{b.String(), true})
		case strings.IndexByte("(),;=", c) >= 0:
			out = append(out, sqlTok{string(c), false})
			i++
		case c == '!' || c == '<' || c == '>':
			j := i + 1
			for j < len(q) && (q[j] == '=' || q[j] == '>') {
				j++
			}
			out = append(out, sqlTok{q[i:j], false})
			i = j
		default:
			j := i
			for j < len(q) && strings.IndexByte(" \t\r\n'\"(),;=!<>", q[j]) < 0 {
				j++
			}
			out = append(out, sqlTok{q[i:j], false})
			i = j
		}
	}
	return out
}

// sqlStatements splits a query on the semicolons outside quotes.
func sqlStatements(q string) []string {
	var out []string
	var quote byte
	start := 0
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == ';':
			out = append(out, q[start:i])
			start = i + 1
		}
	}
	return append(out, q[start:])
}

// sqlQueryArg is the "query" of a sql tool call's arguments.
func sqlQueryArg(args []byte) string {
	var a struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(args, &a)
	return a.Query
}
