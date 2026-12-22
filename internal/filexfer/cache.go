package filexfer

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	defaultMaxCacheBatches = 3
	defaultMaxCacheAge     = 30 * time.Minute
)

// ClipCache manages short-lived staging directories for clipboard file transfers.
type ClipCache struct {
	mu         sync.Mutex
	baseDir    string
	maxBatches int
	maxAge     time.Duration
}

// NewClipCache creates a clipboard staging cache rooted at baseDir.
func NewClipCache(baseDir string) *ClipCache {
	return &ClipCache{
		baseDir:    baseDir,
		maxBatches: defaultMaxCacheBatches,
		maxAge:     defaultMaxCacheAge,
	}
}

// PrepareBatchDir creates a unique batch subdirectory inheriting user permissions (0o755).
func (c *ClipCache) PrepareBatchDir() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.MkdirAll(c.baseDir, 0o755); err != nil {
		return "", err
	}
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	name := fmt.Sprintf("b-%d-%s", time.Now().UnixNano(), hex.EncodeToString(rb[:]))
	dir := filepath.Join(c.baseDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// Prune removes expired batch directories and keeps at most maxBatches newest batches.
func (c *ClipCache) Prune() {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.baseDir)
	if err != nil {
		return
	}
	type batchInfo struct {
		path string
		mod  time.Time
	}
	var batches []batchInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(c.baseDir, e.Name())
		fi, err := e.Info()
		if err != nil {
			continue
		}
		batches = append(batches, batchInfo{path: p, mod: fi.ModTime()})
	}
	sort.Slice(batches, func(i, j int) bool {
		return batches[i].mod.After(batches[j].mod)
	})
	now := time.Now()
	for i, b := range batches {
		if i >= c.maxBatches || (c.maxAge > 0 && now.Sub(b.mod) > c.maxAge) {
			_ = os.RemoveAll(b.path)
		}
	}
}
