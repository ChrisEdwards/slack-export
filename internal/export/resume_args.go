package export

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chrisedwards/slack-export/internal/slack"
	"github.com/rusq/slackdump/v4/source"
)

func resumeArgs(
	ctx context.Context,
	archiveDir string,
	tracked []slack.Channel,
	counts *slack.CountsResponse,
	opts ResumeOptions,
) ([]string, bool, error) {
	src, err := source.Load(ctx, archiveDir)
	if err != nil {
		return nil, false, fmt.Errorf("loading archive checkpoints: %w", err)
	}
	defer func() { _ = src.Close() }()

	latest, err := src.Latest(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("reading archive checkpoints: %w", err)
	}
	coverageStart, err := archiveCoverageStart(archiveDir)
	if err != nil {
		return nil, false, fmt.Errorf("reading archive coverage: %w", err)
	}
	if coverageStart.IsZero() {
		return nil, false, fmt.Errorf("archive coverage start unknown; refusing unbounded resume")
	}
	if opts.Dedupe {
		return fullSweepResumeArgsFromLatest(tracked, latest, coverageStart), true, nil
	}
	checkpoints := make(map[string]time.Time)
	for link, ts := range latest {
		key := fmt.Sprint(link)
		if !strings.Contains(key, ":") {
			checkpoints[key] = ts
		}
	}
	moved := movedResumeChannelIDs(tracked, checkpoints, countsLatestByID(counts), coverageStart)
	args := scopedResumeArgsFromLatest(tracked, latest, checkpoints, moved, coverageStart)
	return args, len(moved) > 0, nil
}

func fullSweepResumeArgsFromLatest[K interface {
	fmt.Stringer
	comparable
}](tracked []slack.Channel, latest map[K]time.Time, coverageStart time.Time) []string {
	trackedIDs := channelIDs(tracked)
	trackedSet := channelIDSet(trackedIDs)
	checkpoints := make(map[string]bool, len(latest))
	args := make([]string, 0)
	for link := range latest {
		key := fmt.Sprint(link)
		channelID := strings.SplitN(key, ":", 2)[0]
		if strings.Contains(key, ":") {
			continue
		}
		checkpoints[channelID] = true
	}
	for link := range latest {
		key := fmt.Sprint(link)
		channelID := strings.SplitN(key, ":", 2)[0]
		if !trackedSet[channelID] {
			args = append(args, "^"+key)
		}
	}
	if !coverageStart.IsZero() {
		for _, id := range trackedIDs {
			if !checkpoints[id] {
				args = append(args, id+","+coverageStart.UTC().Format(slackdumpTimeFormat))
			}
		}
	}
	return args
}
