package agentprofile

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/protocol"
)

// Cache stores canonical AgentProfile bundles on disk keyed by content_hash so syred
// avoids recompiling or re-fetching unchanged profiles.
type Cache struct {
	dir string
}

// NewCache returns a Cache rooted at dir.
func NewCache(dir string) *Cache {
	return &Cache{dir: dir}
}

func (c *Cache) pathFor(hash string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'f') || (r >= '0' && r <= '9') || (r >= 'A' && r <= 'F') || r == '-' || r == '_' {
			return r
		}
		return -1
	}, hash)
	if clean == "" {
		return ""
	}
	return filepath.Join(c.dir, clean+".json")
}

// Put writes p into the local content-hash cache.
func (c *Cache) Put(p *protocol.AgentProfile) error {
	if c == nil || c.dir == "" || p == nil {
		return nil
	}
	hash := strings.TrimSpace(p.ContentHash)
	if hash == "" {
		hash = p.ComputeContentHash()
	}
	dst := c.pathFor(hash)
	if dst == "" {
		return nil
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o600)
}

// Get retrieves a cached AgentProfile by content_hash.
func (c *Cache) Get(contentHash string) (*protocol.AgentProfile, bool) {
	if c == nil || c.dir == "" || strings.TrimSpace(contentHash) == "" {
		return nil, false
	}
	dst := c.pathFor(contentHash)
	if dst == "" {
		return nil, false
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		return nil, false
	}
	var p protocol.AgentProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false
	}
	return &p, true
}
