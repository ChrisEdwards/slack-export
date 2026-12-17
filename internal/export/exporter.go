// Package export orchestrates the Slack export workflow.
package export

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chrisedwards/slack-export/internal/channels"
	"github.com/chrisedwards/slack-export/internal/config"
	"github.com/chrisedwards/slack-export/internal/slack"
)

// Exporter orchestrates the export workflow for Slack channels.
type Exporter struct {
	cfg        *config.Config
	edgeClient *slack.EdgeClient
	slackdump  string
	creds      *slack.Credentials
}

type SyncOptions struct {
	Full bool
}

// NewExporter creates an Exporter with Slack credentials, Edge API, and slackdump.
func NewExporter(cfg *config.Config) (*Exporter, error) {
	creds, err := slack.LoadCredentials()
	if err != nil {
		return nil, fmt.Errorf("loading credentials: %w", err)
	}
	if err := creds.Validate(); err != nil {
		return nil, fmt.Errorf("invalid credentials: %w", err)
	}

	sdPath, err := FindSlackdump()
	if err != nil {
		return nil, err
	}

	edgeClient := slack.NewEdgeClient(creds)
	if _, err := edgeClient.AuthTest(context.Background()); err != nil {
		return nil, fmt.Errorf("verifying credentials: %w", err)
	}

	return &Exporter{cfg: cfg, edgeClient: edgeClient, slackdump: sdPath, creds: creds}, nil
}

// Config returns the exporter's configuration.
func (e *Exporter) Config() *config.Config {
	return e.cfg
}

// EdgeClient returns the Edge API client.
func (e *Exporter) EdgeClient() *slack.EdgeClient {
	return e.edgeClient
}

// SlackdumpPath returns the path to the slackdump binary.
func (e *Exporter) SlackdumpPath() string {
	return e.slackdump
}

// Credentials returns the Slack credentials.
func (e *Exporter) Credentials() *slack.Credentials {
	return e.creds
}

// ArchiveDir returns the workspace-specific persistent archive directory.
func (e *Exporter) ArchiveDir() (string, error) {
	workspace := e.creds.Workspace
	if workspace == "" {
		workspace = e.creds.TeamID
	}
	return WorkspaceArchiveDir(e.cfg, workspace)
}

// WorkspaceArchiveDir returns the archive directory for a workspace name.
func WorkspaceArchiveDir(cfg *config.Config, workspace string) (string, error) {
	base, err := expandPath(cfg.ArchiveDir)
	if err != nil {
		return "", err
	}
	if workspace == "" {
		return "", errors.New("workspace name is required for archive path")
	}
	return filepath.Join(base, sanitizePathPart(workspace)), nil
}

// ConfigSeedDate returns the configured or inferred seed date.
func ConfigSeedDate(cfg *config.Config, now time.Time) (string, error) {
	return (&Exporter{cfg: cfg}).seedDate(now)
}

// ConfigRenderWindow returns the normal render window for a config.
func ConfigRenderWindow(cfg *config.Config, now time.Time) (string, string, error) {
	return (&Exporter{cfg: cfg}).renderWindow(now)
}

// ExportDate renders Slack messages for a single date from the archive database.
func (e *Exporter) ExportDate(ctx context.Context, date string) error {
	return e.ExportRange(ctx, date, date)
}

// ExportRange renders Slack messages for all dates in a range from the archive database.
func (e *Exporter) ExportRange(ctx context.Context, from, to string) error {
	if _, err := datesInRange(from, to, e.cfg.Timezone); err != nil {
		return err
	}

	seedDate, err := e.seedDate(time.Now())
	if err != nil {
		return err
	}
	if from < seedDate {
		return fmt.Errorf(
			"date %s predates archive seed_date %s; reseed with an earlier seed_date, "+
				"run slackdump archive -time-from, then render --full",
			from,
			seedDate,
		)
	}

	archiveDir, err := e.ArchiveDir()
	if err != nil {
		return err
	}
	if !archiveExists(archiveDir) {
		return fmt.Errorf("archive does not exist at %s; run slack-export sync first", archiveDir)
	}

	writes, err := RenderArchiveRange(ctx, archiveDir, e.cfg.OutputDir, from, to, e.cfg.Timezone)
	if err != nil {
		return err
	}
	fmt.Printf("Rendered %s through %s (%d changed file(s))\n", from, to, writes)
	return nil
}

// Sync refreshes the persistent archive and renders changed markdown files.
func (e *Exporter) Sync(ctx context.Context, now time.Time, opts SyncOptions) (err error) {
	stats := syncStats{start: time.Now(), full: opts.Full, refresh: "none", render: "none"}
	defer func() { stats.report(err) }()
	dir, err := e.ArchiveDir()
	if err != nil {
		return err
	}
	lock, acquired, err := acquireArchiveLock(dir)
	if err != nil {
		return err
	}
	if !acquired {
		if opts.Full {
			return errors.New("archive refresh already in progress")
		}
		fmt.Println("refresh/render skipped, sweep active")
		stats.render = "locked"
		return nil
	}
	defer func() { _ = lock.Release() }()
	if !opts.Full {
		warnIfSweepStale(dir, now)
	}

	snapshot, err := e.trackedChannels(ctx, &stats)
	if err != nil {
		return err
	}
	tracked := snapshot.channels
	stats.channels = len(tracked)
	if len(tracked) == 0 {
		fmt.Println("No tracked channels found")
		return nil
	}
	bootstrap := !archiveExists(dir)
	previous, err := loadRenderCheckpoint(dir, bootstrap)
	if err != nil {
		return err
	}
	if bootstrap {
		stats.refresh = "bootstrap"
		err = e.bootstrap(ctx, dir, channelIDs(tracked), now, opts, &stats)
	} else {
		err = e.resumeArchive(ctx, dir, tracked, snapshot.counts, opts, &stats)
	}
	if err != nil {
		return err
	}
	if bootstrap || opts.Full {
		if err := markSweepSuccess(dir, now); err != nil {
			return err
		}
	}
	if err := saveChannelNames(dir, tracked); err != nil {
		return fmt.Errorf("saving channel names: %w", err)
	}
	return e.renderSync(ctx, dir, snapshot, now, previous, bootstrap, &stats)
}

func (e *Exporter) bootstrap(
	ctx context.Context, dir string, ids []string, now time.Time, opts SyncOptions, stats *syncStats,
) error {
	seed, err := e.seedDate(now)
	if err != nil {
		return err
	}
	start, _, err := GetDateBounds(seed, e.cfg.Timezone)
	if err != nil {
		return err
	}
	fmt.Printf("Bootstrapping archive from %s into %s\n", seed, dir)
	var apiConfig string
	if opts.Full {
		apiConfig, err = writeSweepAPIConfig(dir)
		if err != nil {
			return err
		}
	}
	defer measure(&stats.slackdump)()
	return BootstrapArchive(ctx, e.slackdump, dir, ids, start, apiConfig)
}

func (e *Exporter) resumeArchive(
	ctx context.Context, dir string, tracked []slack.Channel, counts *slack.CountsResponse,
	syncOpts SyncOptions, stats *syncStats,
) error {
	opts, err := e.resumeOptions(dir, syncOpts)
	if err != nil {
		return err
	}
	start := time.Now()
	args, hasWork, err := resumeArgs(ctx, dir, tracked, counts, opts)
	stats.scoping = time.Since(start)
	if err != nil {
		return err
	}
	if !hasWork {
		stats.refresh = "current"
		fmt.Println("Archive already current")
		return nil
	}
	stats.refresh = "resume"
	fmt.Printf("Resuming archive with %d scoped entity arg(s)\n", len(args))
	defer measure(&stats.slackdump)()
	if err := ResumeArchive(ctx, e.slackdump, dir, args, opts); err != nil {
		return fmt.Errorf("resuming archive: %w", err)
	}
	return nil
}

type discovery struct {
	channels []slack.Channel
	counts   *slack.CountsResponse
	users    slack.UserIndex
}

func (e *Exporter) trackedChannels(ctx context.Context, stats *syncStats) (*discovery, error) {
	start := time.Now()
	userIndex, err := e.edgeClient.FetchUsers(ctx)
	stats.users = time.Since(start)
	if err != nil {
		return nil, fmt.Errorf("fetching users: %w", err)
	}
	defer measure(&stats.discovery)()
	cache := slack.NewUserCache(slack.DefaultCachePath())
	if err := cache.Load(); err != nil {
		return nil, fmt.Errorf("loading user cache: %w", err)
	}
	resolver := slack.NewUserResolver(userIndex, cache, e.edgeClient)
	all, counts, err := e.edgeClient.ChannelsAndCounts(ctx, time.Time{}, resolver)
	if err != nil {
		return nil, fmt.Errorf("getting active channels: %w", err)
	}
	if err := cache.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to save user cache: %v\n", err)
	}
	return &discovery{
		channels: channels.FilterChannels(all, e.cfg.Include, e.cfg.Exclude),
		counts:   counts,
		users:    userIndex,
	}, nil
}

func (e *Exporter) resumeOptions(archiveDir string, syncOpts SyncOptions) (ResumeOptions, error) {
	if syncOpts.Full {
		apiConfigPath, err := writeSweepAPIConfig(archiveDir)
		if err != nil {
			return ResumeOptions{}, err
		}
		return ResumeOptions{
			Lookback:            "90d",
			SkipStaleThreads:    "90d",
			SkipCompleteThreads: true,
			Dedupe:              true,
			APIConfigPath:       apiConfigPath,
		}, nil
	}
	return ResumeOptions{
		Lookback:            e.cfg.Lookback,
		SkipStaleThreads:    e.cfg.SkipStaleThreads,
		SkipCompleteThreads: e.cfg.SkipCompleteThreads,
	}, nil
}

func scopedResumeArgsFromLatest[K interface {
	fmt.Stringer
	comparable
}](
	tracked []slack.Channel,
	latest map[K]time.Time,
	checkpoints map[string]time.Time,
	movedIDs []string,
	coverageStart time.Time,
) []string {
	if len(movedIDs) == 0 {
		return nil
	}

	trackedSet := channelIDSet(channelIDs(tracked))
	movedSet := channelIDSet(movedIDs)
	args := make([]string, 0, len(latest))
	for link := range latest {
		key := fmt.Sprint(link)
		channelID := strings.SplitN(key, ":", 2)[0]
		if !trackedSet[channelID] || !movedSet[channelID] {
			args = append(args, "^"+key)
		}
	}

	for _, id := range movedIDs {
		if _, ok := checkpoints[id]; !ok {
			// A checkpoint-less channel would otherwise be fetched from the
			// beginning of its history (plus every thread ever posted in it).
			// Bound it at the archive coverage start; nothing older is rendered.
			args = append(args, id+","+coverageStart.UTC().Format(slackdumpTimeFormat))
		}
	}

	return args
}

func movedResumeChannelIDs(
	tracked []slack.Channel,
	checkpoints map[string]time.Time,
	countLatest map[string]time.Time,
	coverageStart time.Time,
) []string {
	var moved []string
	for _, ch := range tracked {
		checkpoint, ok := checkpoints[ch.ID]
		if !ok {
			if latest, ok := countLatest[ch.ID]; ok && !coverageStart.IsZero() && latest.Before(coverageStart) {
				continue
			}
			moved = append(moved, ch.ID)
			continue
		}
		if latest, ok := countLatest[ch.ID]; ok && latest.After(checkpoint) {
			moved = append(moved, ch.ID)
		}
	}
	return moved
}

func countsLatestByID(counts *slack.CountsResponse) map[string]time.Time {
	result := make(map[string]time.Time)
	add := func(snapshot slack.ChannelSnapshot) {
		latest := laterSlackTS(snapshot.Latest, snapshot.ThreadLatest)
		if !latest.IsZero() {
			result[snapshot.ID] = latest
		}
	}
	for _, ch := range counts.Channels {
		add(ch)
	}
	for _, im := range counts.IMs {
		add(im)
	}
	for _, mpim := range counts.MPIMs {
		add(mpim)
	}
	return result
}

func laterSlackTS(a, b string) time.Time {
	at, _ := slack.ParseSlackTS(a)
	bt, _ := slack.ParseSlackTS(b)
	if bt.After(at) {
		return bt
	}
	return at
}

func channelIDs(chans []slack.Channel) []string {
	ids := make([]string, 0, len(chans))
	for _, ch := range chans {
		ids = append(ids, ch.ID)
	}
	return ids
}

func renderTargetDateRange(targets []renderTarget) (string, string) {
	if len(targets) == 0 {
		return "", ""
	}
	from, to := targets[0].date, targets[0].date
	for _, target := range targets[1:] {
		if target.date < from {
			from = target.date
		}
		if target.date > to {
			to = target.date
		}
	}
	return from, to
}

func warnIfSweepStale(archiveDir string, now time.Time) {
	last, ok, err := lastSweepSuccess(archiveDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to read last full sweep success: %v\n", err)
		return
	}
	if !ok {
		fmt.Fprintln(os.Stderr, "Warning: no successful full sweep recorded; schedule slack-export sync --full")
		return
	}
	if now.Sub(last) > 30*24*time.Hour {
		fmt.Fprintf(os.Stderr, "Warning: last successful full sweep was %s; schedule slack-export sync --full\n",
			last.Format("2006-01-02"))
	}
}

func channelIDSet(ids []string) map[string]bool {
	result := make(map[string]bool, len(ids))
	for _, id := range ids {
		result[id] = true
	}
	return result
}
