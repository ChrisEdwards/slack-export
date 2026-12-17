package export

import (
	"fmt"
	"os"
	"time"
)

type syncStats struct {
	start    time.Time
	full     bool
	refresh  string
	render   string
	channels int
	targets  int
	writes   int

	users     time.Duration
	discovery time.Duration
	scoping   time.Duration
	slackdump time.Duration
	planning  time.Duration
	rendering time.Duration
}

func measure(dst *time.Duration) func() {
	start := time.Now()
	return func() { *dst = time.Since(start) }
}

func (s syncStats) report(err error) {
	fmt.Fprintf(os.Stderr, "sync_timing ok=%t full=%t refresh=%s render=%s channels=%d targets=%d writes=%d "+
		"users_ms=%d discovery_ms=%d scoping_ms=%d slackdump_ms=%d planning_ms=%d render_ms=%d total_ms=%d\n",
		err == nil, s.full, s.refresh, s.render, s.channels, s.targets, s.writes,
		s.users.Milliseconds(), s.discovery.Milliseconds(), s.scoping.Milliseconds(),
		s.slackdump.Milliseconds(), s.planning.Milliseconds(), s.rendering.Milliseconds(),
		time.Since(s.start).Milliseconds())
}
