package sysmetrics

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

// RecordDirs returns unique recording roots from path configs and storage pools.
func RecordDirs(defaultRecordPath string, pathConfs map[string]*conf.Path) []string {
	seen := make(map[string]struct{})
	add := func(recordPath string) {
		if recordPath == "" {
			return
		}
		dir := recordRoot(recordPath)
		if dir == "" {
			return
		}
		seen[dir] = struct{}{}
	}

	add(defaultRecordPath)
	for _, pc := range pathConfs {
		if pc == nil {
			continue
		}
		if len(pc.StorageDisks) > 0 {
			for _, disk := range pc.StorageDisks {
				add(disk)
			}
			continue
		}
		add(pc.RecordPath)
	}

	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func recordRoot(recordPath string) string {
	abs, err := filepath.Abs(recordPath)
	if err != nil {
		abs = recordPath
	}
	abs = filepath.Clean(abs)

	// Storage disks are concrete directories. CommonPath is for record templates:
	// with no "%" it drops the final segment (/mnt/sdb1 -> /mnt), and statfs then
	// reports the parent filesystem. Keep the configured path; the collector
	// resolves it to the real mount point.
	if !strings.Contains(recordPath, "%") && !strings.Contains(abs, "%") {
		if abs == "" || abs == "." {
			return recordPath
		}
		return abs
	}

	common := recordstore.CommonPath(abs)
	if common == "" || common == "." {
		if abs == "" || abs == "." {
			return recordPath
		}
		return abs
	}
	return common
}

func existingAncestor(path string) string {
	cur := path
	for {
		if st, err := os.Stat(cur); err == nil && st.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		cur = parent
	}
}
