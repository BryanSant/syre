package observe

import (
	"os"
	"strings"
	"sync"
	"time"
)

// listing is the last full listing of one store directory.
type listing struct {
	at     time.Time
	recent []string // written within claudeRecentKeep then
}

// candidateSet is the files of a store worth a stat on one poll, without duplicates.
type candidateSet struct {
	out []string
	has map[string]bool
}

func (c *candidateSet) add(f string) {
	if f != "" && !c.has[f] {
		c.has[f] = true
		c.out = append(c.out, f)
	}
}

// addAlive adds the files of the sessions alive at the last poll whose keys start with
// prefix (the source's and account's).
func (c *candidateSet) addAlive(prevAlive map[string]string, prefix string) {
	for key, path := range prevAlive {
		if strings.HasPrefix(key, prefix) {
			c.add(path)
		}
	}
}

// startCandidates begins a poll's candidates for the store directory dir. When a full
// listing is due (none yet, or every has passed since the last; every 0 means def) it
// is every file list returns, and full is true: those written within claudeRecentKeep
// are remembered. Otherwise it is the recent files of the last listing, to which the
// source adds what else is worth a stat (today's directories, live sessions' files).
// mu guards listed.
func startCandidates(mu *sync.Mutex, listed *map[string]*listing, dir string, every, def time.Duration, list func() []string) (set *candidateSet, full bool) {
	now := time.Now()
	mu.Lock()
	ls := (*listed)[dir]
	mu.Unlock()
	if every == 0 {
		every = def
	}
	if ls == nil || now.Sub(ls.at) >= every {
		files := list()
		ls = &listing{at: now}
		for _, f := range files {
			if info, err := os.Stat(f); err == nil && now.Sub(info.ModTime()) < claudeRecentKeep {
				ls.recent = append(ls.recent, f)
			}
		}
		mu.Lock()
		if *listed == nil {
			*listed = map[string]*listing{}
		}
		(*listed)[dir] = ls
		mu.Unlock()
		return &candidateSet{out: files}, true
	}
	set = &candidateSet{has: make(map[string]bool, len(ls.recent))}
	for _, f := range ls.recent {
		set.add(f)
	}
	return set, false
}
