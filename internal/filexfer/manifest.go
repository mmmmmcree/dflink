package filexfer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	ErrTooLarge     = errors.New("transfer exceeds maximum allowed size")
	ErrTooManyFiles = errors.New("transfer exceeds maximum allowed file count")
)

// PlanLimits caps the total number of entries and bytes allowed in a transfer.
// Zero or negative values mean unlimited.
type PlanLimits struct {
	MaxBytes   int64
	MaxEntries int
}

// PlanEntry describes a single file or directory to be transferred.
type PlanEntry struct {
	RelPath  string
	FullPath string
	IsDir    bool
	Size     int64
	Mode     uint32
	ModTime  time.Time
}

// Plan is a validated, deterministically sorted snapshot of files/directories to transfer.
type Plan struct {
	Entries    []PlanEntry
	TopNames   []string
	FileCount  int
	TotalBytes int64
	Signature  string
	SingleFile bool
	RootName   string
}

func disambiguateTopName(name string, used map[string]struct{}) string {
	key := strings.ToLower(name)
	if _, exists := used[key]; !exists {
		used[key] = struct{}{}
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		ck := strings.ToLower(cand)
		if _, exists := used[ck]; !exists {
			used[ck] = struct{}{}
			return cand
		}
	}
}

// BuildPlan walks paths, validates entry types and limits eagerly, and computes a deterministic signature.
func BuildPlan(paths []string, limits PlanLimits) (*Plan, error) {
	seenPaths := make(map[string]struct{}, len(paths))
	var cleaned []string
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		p = filepath.Clean(p)
		if _, dup := seenPaths[p]; dup {
			continue
		}
		seenPaths[p] = struct{}{}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		return nil, errors.New("no valid source paths specified")
	}

	plan := &Plan{}
	usedTop := make(map[string]struct{}, len(cleaned))
	addEntry := func(e PlanEntry) error {
		if limits.MaxEntries > 0 && len(plan.Entries)+1 > limits.MaxEntries {
			return fmt.Errorf("%w (limit %d)", ErrTooManyFiles, limits.MaxEntries)
		}
		if !e.IsDir {
			if limits.MaxBytes > 0 && plan.TotalBytes+e.Size > limits.MaxBytes {
				return fmt.Errorf("%w (limit %d bytes)", ErrTooLarge, limits.MaxBytes)
			}
			plan.FileCount++
			plan.TotalBytes += e.Size
		}
		plan.Entries = append(plan.Entries, e)
		return nil
	}

	for _, src := range cleaned {
		info, err := os.Stat(src)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("unsupported non-regular file: %s", src)
		}
		topName := filepath.Base(src)
		if topName == "" || topName == "." || topName == string(filepath.Separator) {
			topName = "folder"
		}
		topName = disambiguateTopName(topName, usedTop)
		plan.TopNames = append(plan.TopNames, topName)

		if !info.IsDir() {
			if err := addEntry(PlanEntry{
				RelPath:  topName,
				FullPath: src,
				IsDir:    false,
				Size:     info.Size(),
				Mode:     uint32(info.Mode().Perm()),
				ModTime:  info.ModTime(),
			}); err != nil {
				return nil, err
			}
			continue
		}

		// Record the root directory itself so empty folders are preserved.
		if err := addEntry(PlanEntry{
			RelPath:  topName,
			FullPath: src,
			IsDir:    true,
			Mode:     uint32(info.Mode().Perm()),
			ModTime:  info.ModTime(),
		}); err != nil {
			return nil, err
		}

		walkErr := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == src {
				return nil
			}
			// Skip symlinks and special files inside directories to avoid loops and device reads.
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(filepath.Join(topName, rel))
			relSlash, err = SanitizeRelPath(relSlash)
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if fi.IsDir() {
				return addEntry(PlanEntry{
					RelPath:  relSlash,
					FullPath: path,
					IsDir:    true,
					Mode:     uint32(fi.Mode().Perm()),
					ModTime:  fi.ModTime(),
				})
			}
			if !fi.Mode().IsRegular() {
				return nil
			}
			return addEntry(PlanEntry{
				RelPath:  relSlash,
				FullPath: path,
				IsDir:    false,
				Size:     fi.Size(),
				Mode:     uint32(fi.Mode().Perm()),
				ModTime:  fi.ModTime(),
			})
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	if len(plan.Entries) == 0 {
		return nil, errors.New("no transferable files found")
	}

	sort.Slice(plan.Entries, func(i, j int) bool {
		return plan.Entries[i].RelPath < plan.Entries[j].RelPath
	})

	h := sha256.New()
	for _, e := range plan.Entries {
		fmt.Fprintf(h, "%d:%s|%v|%d|%d\n", len(e.RelPath), e.RelPath, e.IsDir, e.Size, e.ModTime.UnixNano())
	}
	plan.Signature = hex.EncodeToString(h.Sum(nil))
	plan.SingleFile = len(cleaned) == 1 && len(plan.Entries) == 1 && !plan.Entries[0].IsDir
	if len(plan.TopNames) == 1 {
		plan.RootName = plan.TopNames[0]
	}
	return plan, nil
}

// EqualPathSets reports whether two path slices contain the same cleaned paths ignoring order.
func EqualPathSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	ca := make([]string, len(a))
	cb := make([]string, len(b))
	for i := range a {
		ca[i] = filepath.Clean(a[i])
		cb[i] = filepath.Clean(b[i])
	}
	sort.Strings(ca)
	sort.Strings(cb)
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
}
