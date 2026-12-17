package export

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chrisedwards/slack-export/internal/slack"
)

const checkpointFile = ".slack-export-render.json"

type renderCheckpoint struct {
	Session int64  `json:"session"`
	Digest  string `json:"digest"`
}

func (c renderCheckpoint) save(dir string) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, checkpointFile)
	// The workspace lock serializes writers. Leave the previous checkpoint intact on failure.
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func loadRenderCheckpoint(dir string, bootstrap bool) (renderCheckpoint, error) {
	var prior renderCheckpoint
	if bootstrap {
		return prior, nil
	}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, checkpointFile)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return prior, err
	}
	last, err := lastFinishedSession(dir)
	if err != nil {
		return prior, err
	}
	if json.Unmarshal(data, &prior) == nil && prior.Session >= 0 && prior.Session <= last {
		return prior, nil
	}
	// Establish a starting point before the first refresh. A blank digest forces
	// a lookback render and lets us replay new rows if that render fails.
	prior = renderCheckpoint{Session: last}
	return prior, prior.save(dir)
}

type renderWindow struct {
	from, to string
	dates    []string
}

// Hash the same lookback the fallback would repair. Ignore unrelated older files.
// The checkpoint contains only the digest and session number, never Slack content.
func (e *Exporter) renderDigest(dir string, window renderWindow, users slack.UserIndex) (string, error) {
	output, err := filepath.Abs(e.cfg.OutputDir)
	if err != nil {
		return "", err
	}
	names, err := os.ReadFile(channelNamesPath(dir))
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode([]any{e.cfg, output, window.dates, names, users}); err != nil {
		return "", err
	}
	for _, day := range window.dates {
		root := filepath.Join(output, day)
		files, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, file := range files {
			if !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".md") {
				continue
			}
			data, err := os.ReadFile(filepath.Clean(filepath.Join(root, file.Name())))
			if err != nil {
				return "", err
			}
			_, _ = fmt.Fprintf(h, "%s/%q %x\n", day, file.Name(), sha256.Sum256(data))
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func (e *Exporter) renderSync(
	ctx context.Context, dir string, snapshot *discovery, now time.Time,
	prior renderCheckpoint, bootstrap bool, stats *syncStats,
) error {
	start := time.Now()
	from, to, err := e.renderWindow(now)
	if err != nil {
		return err
	}
	dates, err := datesInRange(from, to, e.cfg.Timezone)
	if err != nil {
		return err
	}
	window := renderWindow{from, to, dates}
	session, err := lastFinishedSession(dir)
	if err != nil {
		return err
	}
	var targets []renderTarget
	if !bootstrap && session > prior.Session {
		targets, err = writtenResumeRenderTargets(dir, e.cfg.Timezone, prior.Session)
		if err != nil {
			return fmt.Errorf("loading written resume render targets: %w", err)
		}
	}
	digest, err := e.renderDigest(dir, window, snapshot.users)
	if err != nil {
		return err
	}
	stats.planning = time.Since(start)
	stats.targets = len(targets)
	stats.render = renderMode(bootstrap, prior.Digest, digest, len(targets))
	start = time.Now()
	err = e.renderChanges(ctx, dir, window, snapshot.channels, targets, stats)
	stats.rendering = time.Since(start)
	if err != nil {
		return err
	}
	if stats.writes > 0 {
		digest, err = e.renderDigest(dir, window, snapshot.users)
		if err != nil {
			return err
		}
	}
	next := renderCheckpoint{Session: session, Digest: digest}
	if next == prior {
		return nil
	}
	return next.save(dir)
}

func renderMode(bootstrap bool, previous, current string, targets int) string {
	switch {
	case bootstrap:
		return "bootstrap"
	case previous == "":
		return "initial"
	case previous != current:
		return "repair"
	case targets > 0:
		return "targets"
	default:
		return "skip"
	}
}

func (e *Exporter) renderChanges(
	ctx context.Context, dir string, window renderWindow, tracked []slack.Channel,
	targets []renderTarget, stats *syncStats,
) error {
	if stats.render == "skip" {
		fmt.Println("Archive output current (0 changed file(s))")
		return nil
	}
	if stats.render != "targets" {
		n, err := RenderArchiveRangeForChannels(ctx, dir, e.cfg.OutputDir,
			window.from, window.to, e.cfg.Timezone, channelIDs(tracked))
		stats.writes = n
		if err != nil {
			return err
		}
		fmt.Printf("Rendered %s through %s (%d changed file(s))\n", window.from, window.to, n)
		// A late reply can update a day outside the normal repair window.
		outside := targets[:0]
		for _, target := range targets {
			if target.date < window.from || target.date > window.to {
				outside = append(outside, target)
			}
		}
		targets = outside
	}
	if len(targets) == 0 {
		return nil
	}
	n, err := RenderArchiveTargets(ctx, dir, e.cfg.OutputDir, e.cfg.Timezone, targets)
	stats.writes += n
	if err != nil {
		return err
	}
	from, to := renderTargetDateRange(targets)
	fmt.Printf("Rendered changed archive rows for %s through %s (%d changed file(s))\n", from, to, n)
	return nil
}
