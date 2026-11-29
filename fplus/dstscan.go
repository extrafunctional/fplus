package fplus

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"exfun.app/fplus/fplusconfig"
)

// dstScan is fplus dst scan OWNER/REPO: the repository's recent GitHub
// Actions runs, read with the person's own GitHub sign-in (ghscan), and the
// tests that failed then passed at the same commit (flakeparse): which of
// its tests are flaky, ranked, each with the TEST to hunt.
func dstScan(ctx context.Context, cfg *fplusconfig.Config, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("dst scan", flag.ContinueOnError)
	days := fs.Int("days", 14, "how many days of CI history to read")
	team := fs.String("team", "", "the team whose f+ reads of GitHub these are (default this machine's, or EXFUN_TEAM)")
	maxRuns := fs.Int("max-runs", 400, "the most runs read, all workflows together: past it, runs are sampled evenly (retried runs always read; 0: all)")
	maxRequests := fs.Int("max-requests", 1500, "stop after this many reads of GitHub, keeping what was read (0: no cap); through f+ a team has 2000 uncached reads a day (answers kept are free), shown when the scan starts")
	enoughFlag := fs.Int("enough", 40, "stop once this many jobs show failing tests: enough flake evidence (0: read the whole window)")
	var workflows stringList
	fs.Var(&workflows, "workflow", "a workflow's file name or ID to read (again for more; default: every active one)")
	dir := fs.String("dir", "", "where what was read is kept (default: fplus/scan/OWNER/REPO in your cache folder; a second scan fetches only what is new)")
	asJSON := fs.Bool("json", false, "print the flake records as JSON lines (the flake record shape)")
	rest, err := ParseInterspersed(fs, args)
	if err != nil {
		return err
	}
	var repo string
	if len(rest) == 1 {
		repo = rest[0]
	}
	if len(rest) > 1 || strings.Count(repo, "/") != 1 {
		return errors.New("usage: fplus dst scan OWNER/REPO [-days 14] [-workflow NAME] [-team TEAM] [-max-runs 400] [-max-requests 1500] [-enough 40] [-dir DIR] [-json]")
	}
	var wf []string
	for _, w := range workflows {
		wf = append(wf, strings.Split(w, ",")...)
	}
	root := ""
	if *dir == "" {
		c, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no cache folder to keep the scan in (%v): give one with -dir", err)
		}
		root = filepath.Join(c, "fplus", "scan")
		*dir = filepath.Join(root, strings.ToLower(repo))
		if err := os.MkdirAll(*dir, 0o755); err != nil {
			return err
		}
		now := time.Now()
		_ = os.Chtimes(*dir, now, now) // last scanned, for pruneScanCache
	}
	partial := ""
	err = flakeScan(ctx, cfg, repo, *dir, scanOpts{Team: *team, Days: *days, Workflows: wf, MinSuccess: 2 * time.Minute, MaxRuns: *maxRuns, MaxRequests: *maxRequests, Enough: *enoughFlag, Partial: &partial})
	if root != "" {
		if size, perr := pruneScanCache(root, *dir, scanCacheCap, scanCacheAge, time.Now()); perr == nil {
			fmt.Fprintf(os.Stderr, "fplus: scans are kept in %s (%d MB of at most %d MB; the least recently scanned repository goes first)\n", root, (size+(1<<20)-1)>>20, scanCacheCap>>20)
		}
	} else {
		fmt.Fprintf(os.Stderr, "fplus: the scan is kept in %s\n", *dir)
	}
	if err != nil {
		return err
	}
	jobs, runs, err := loadScan(*dir, time.Now().UTC().AddDate(0, 0, -*days).Format("2006-01-02"), os.ReadFile)
	if err != nil {
		return err
	}
	recs := correlate(jobs, 2)
	if *asJSON {
		enc := json.NewEncoder(out)
		for _, r := range recs {
			r.Repo = repo
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := fmt.Fprint(out, formatFlaky(rollup(recs), runs, len(jobs), *days)); err != nil {
		return err
	}
	// A scan a cap stopped says so under what it found: the flakes above are from the runs it read.
	if partial != "" {
		_, err = fmt.Fprintln(out, partial)
	}
	return err
}

// fplus dst scan's cache is at most scanCacheCap bytes, and a repository
// not scanned for scanCacheAge is removed.
const (
	scanCacheCap = 500 << 20
	scanCacheAge = 30 * 24 * time.Hour
)

// pruneScanCache removes repositories' scans (root/OWNER/REPO) not scanned
// within age, then the least recently scanned until the rest fit in max
// bytes, never keep; it returns the size left. A repository's scan goes
// whole: a later scan of it then reads it all again, where removing part
// of one would leave runs it skips as read with nothing kept of them.
func pruneScanCache(root, keep string, max int64, age time.Duration, now time.Time) (int64, error) {
	type scan struct {
		dir  string
		used time.Time
		size int64
	}
	owners, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	var scans []scan
	var total int64
	for _, o := range owners {
		if !o.IsDir() {
			continue
		}
		repos, _ := os.ReadDir(filepath.Join(root, o.Name()))
		for _, r := range repos {
			fi, err := r.Info()
			if err != nil || !r.IsDir() {
				continue
			}
			s := scan{dir: filepath.Join(root, o.Name(), r.Name()), used: fi.ModTime()}
			_ = filepath.WalkDir(s.dir, func(_ string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if i, err := d.Info(); err == nil {
						s.size += i.Size()
					}
				}
				return nil
			})
			scans = append(scans, s)
			total += s.size
		}
	}
	sort.Slice(scans, func(i, j int) bool { return scans[i].used.Before(scans[j].used) })
	for _, s := range scans {
		if s.dir == keep || (total <= max && now.Sub(s.used) < age) {
			continue
		}
		if err := os.RemoveAll(s.dir); err != nil {
			return total, err
		}
		total -= s.size
	}
	return total, nil
}
