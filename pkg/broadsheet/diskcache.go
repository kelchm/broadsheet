package broadsheet

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// renderCache tracks recency and enforces a soft byte budget over the on-disk
// master render cache (<CacheDir>/<sourceID>/*.png). Access recency is kept in
// memory so cache hits never modify file mtimes (which are stamped from the
// archived artifact for overwrite detection and ETag validation); after a
// restart, file mtimes serve as a natural fallback favoring newer editions.
type renderCache struct {
	root     string
	maxBytes int64

	mu       sync.Mutex
	lastUsed map[string]time.Time
	pins     map[string]int
}

func newRenderCache(root string, maxBytes int64) *renderCache {
	return &renderCache{
		root:     root,
		maxBytes: maxBytes,
		lastUsed: make(map[string]time.Time),
		pins:     make(map[string]int),
	}
}

func (c *renderCache) touch(path string, at time.Time) {
	p := filepath.Clean(path)
	c.mu.Lock()
	c.lastUsed[p] = at
	c.mu.Unlock()
}

// pin protects path from eviction until a matching unpin call. Refcounted so
// concurrent callers (including singleflight waiters) each hold protection
// until they have opened their own file descriptor.
func (c *renderCache) pin(path string) {
	p := filepath.Clean(path)
	c.mu.Lock()
	c.pins[p]++
	c.mu.Unlock()
}

func (c *renderCache) unpin(path string) {
	p := filepath.Clean(path)
	c.mu.Lock()
	if n := c.pins[p]; n <= 1 {
		delete(c.pins, p)
	} else {
		c.pins[p] = n - 1
	}
	c.mu.Unlock()
}

func (c *renderCache) isPinned(cleanPath string) bool {
	c.mu.Lock()
	pinned := c.pins[cleanPath] > 0
	c.mu.Unlock()
	return pinned
}

type cacheFile struct {
	path string
	size int64
	used time.Time
}

// evict removes orphaned atomic-write temp files (.*.tmp older than 24h) and
// trims cached .png files down to maxBytes, evicting least-recently-used files
// first. Any currently pinned path is skipped so in-flight renders remain
// available until every waiter opens its own descriptor, even if a single
// master exceeds maxBytes.
//
// Callers serialize evict with master writes (under Engine.renderSem).
func (c *renderCache) evict(now time.Time) (int, error) {
	if c.root == "" {
		return 0, nil
	}
	tmpCutoff := now.Add(-24 * time.Hour)

	c.mu.Lock()
	snapshot := make(map[string]time.Time, len(c.lastUsed))
	for k, v := range c.lastUsed {
		snapshot[k] = v
	}
	c.mu.Unlock()

	dirs, err := os.ReadDir(c.root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	var (
		files      []cacheFile
		seen       = make(map[string]bool)
		totalBytes int64
		removed    int
	)

	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(c.root, d.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range entries {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			full := filepath.Clean(filepath.Join(dir, name))
			if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp") {
				if fi, err := f.Info(); err == nil && fi.ModTime().Before(tmpCutoff) {
					if os.Remove(full) == nil {
						removed++
					}
				}
				continue
			}
			if !strings.HasSuffix(name, ".png") {
				continue
			}
			fi, err := f.Info()
			if err != nil {
				continue
			}
			used, ok := snapshot[full]
			if !ok {
				used = fi.ModTime()
			}
			files = append(files, cacheFile{path: full, size: fi.Size(), used: used})
			seen[full] = true
			totalBytes += fi.Size()
		}
	}

	var evicted []string
	if c.maxBytes > 0 && totalBytes > c.maxBytes {
		sort.Slice(files, func(i, j int) bool {
			if !files[i].used.Equal(files[j].used) {
				return files[i].used.Before(files[j].used)
			}
			return files[i].path < files[j].path
		})
		for _, cf := range files {
			if totalBytes <= c.maxBytes {
				break
			}
			if c.isPinned(cf.path) {
				continue
			}
			if os.Remove(cf.path) == nil {
				totalBytes -= cf.size
				removed++
				evicted = append(evicted, cf.path)
			}
		}
	}

	// Prune keys for files that were removed or no longer exist on disk,
	// preserving entries touched concurrently after the snapshot was taken.
	c.mu.Lock()
	for _, p := range evicted {
		if t, ok := c.lastUsed[p]; ok && !t.After(snapshot[p]) {
			delete(c.lastUsed, p)
		}
	}
	for k, t := range c.lastUsed {
		if !seen[k] {
			if prev, existed := snapshot[k]; existed && !t.After(prev) {
				delete(c.lastUsed, k)
			}
		}
	}
	c.mu.Unlock()

	return removed, nil
}
