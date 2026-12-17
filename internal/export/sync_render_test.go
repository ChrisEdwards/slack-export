package export

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chrisedwards/slack-export/internal/config"
	"github.com/chrisedwards/slack-export/internal/slack"
)

func TestDiscoverySharesFreshThreadCountsPerRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "users.list":
			fmt.Fprint(w, `{"ok":true,"members":[]}`)
		case "client.userBoot":
			fmt.Fprint(w, `{"ok":true,"channels":[{"id":"C","name":"test","is_channel":true}]}`)
		case "client.counts":
			fmt.Fprintf(w, `{"ok":true,"channels":[{"id":"C","latest":"100.0","thread_latest":"%d.0"}]}`, 100+calls.Add(1))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.Error(w, "unknown", http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := slack.NewEdgeClient(&slack.Credentials{Token: "test", TeamID: "T1"}).
		WithWorkspaceURL(server.URL + "/").WithSlackAPIURL(server.URL)
	e := &Exporter{cfg: &config.Config{}, edgeClient: client}
	for i := int32(1); i <= 2; i++ {
		s, err := e.trackedChannels(context.Background(), &syncStats{})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.channels) != 1 || s.channels[0].LastMessage.Unix() != 100 {
			t.Fatalf("unexpected discovery: %+v", s.channels)
		}
		latest := countsLatestByID(s.counts)
		if calls.Load() != i || latest["C"].Unix() != 100+int64(i) {
			t.Fatalf("run %d: %d requests, latest %v", i, calls.Load(), latest)
		}
		moved := movedResumeChannelIDs(s.channels, map[string]time.Time{"C": s.channels[0].LastMessage}, latest, time.Time{})
		if len(moved) != 1 || moved[0] != "C" {
			t.Fatalf("missed thread activity: %v", moved)
		}
	}
}

func TestRenderDigestDetectsRecoveryConditions(t *testing.T) {
	dir := t.TempDir()
	output := t.TempDir()
	e := &Exporter{cfg: &config.Config{OutputDir: output, Timezone: "UTC"}}
	window := renderWindow{dates: []string{"2026-07-01"}}
	path := filepath.Join(output, window.dates[0], "channel.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveChannelNames(dir, []slack.Channel{{ID: "C", Name: "channel"}}); err != nil {
		t.Fatal(err)
	}
	digest := func() string {
		t.Helper()
		got, err := e.renderDigest(dir, window, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	missing := digest()
	if err := os.WriteFile(path, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	good := digest()
	if good == missing || good != digest() {
		t.Fatal("unstable digest or missing file undetected")
	}
	if err := os.WriteFile(path, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if good == digest() {
		t.Fatal("same-size edit undetected")
	}
	before := digest()
	e.cfg.Timezone = "America/New_York"
	if before == digest() {
		t.Fatal("timezone change undetected")
	}
	before = digest()
	if err := saveChannelNames(dir, []slack.Channel{{ID: "C", Name: "renamed"}}); err != nil {
		t.Fatal(err)
	}
	if before == digest() {
		t.Fatal("rename undetected")
	}
	before = digest()
	e.cfg.OutputDir = t.TempDir()
	if before == digest() {
		t.Fatal("destination change undetected")
	}
}

func TestQuietResumeAdvancesOnlyAfterSuccessfulRender(t *testing.T) {
	dir := t.TempDir()
	db := openTestArchiveDB(t, dir)
	defer db.Close()
	execTestSQL(t, db, `CREATE TABLE SESSION (ID INTEGER PRIMARY KEY, FINISHED INTEGER, MODE TEXT);
	CREATE TABLE CHUNK (ID INTEGER, SESSION_ID INTEGER);
	CREATE TABLE MESSAGE (CHUNK_ID INTEGER, CHANNEL_ID TEXT, TS TEXT);
	INSERT INTO SESSION VALUES(1,1,'archive');`)
	s := &discovery{channels: []slack.Channel{{ID: "C", Name: "general"}}}
	if err := saveChannelNames(dir, s.channels); err != nil {
		t.Fatal(err)
	}
	e := &Exporter{cfg: &config.Config{OutputDir: t.TempDir(), Timezone: "UTC", Lookback: "1d"}}
	now := time.Date(2026, 7, 3, 15, 0, 0, 0, time.UTC)
	w := renderWindow{dates: []string{"2026-07-01", "2026-07-02", "2026-07-03"}}
	digest, err := e.renderDigest(dir, w, nil)
	if err != nil {
		t.Fatal(err)
	}
	prior := renderCheckpoint{Session: 1, Digest: digest}
	if err := prior.save(dir); err != nil {
		t.Fatal(err)
	}
	execTestSQL(t, db, "INSERT INTO SESSION VALUES(2,1,'resume')")
	stats := &syncStats{}
	if err := e.renderSync(context.Background(), dir, s, now, prior, false, stats); err != nil {
		t.Fatal(err)
	}
	current, err := loadRenderCheckpoint(dir, false)
	if err != nil || stats.render != "skip" || current.Session != 2 {
		t.Fatalf("quiet sync: %+v %+v %v", current, stats, err)
	}
	execTestSQL(t, db, "INSERT INTO SESSION VALUES(3,1,'resume')")
	// A file where a dated directory belongs must fail validation and preserve the checkpoint.
	if err := os.WriteFile(filepath.Join(e.cfg.OutputDir, w.dates[0]), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.renderSync(context.Background(), dir, s, now, current, false, stats); err == nil {
		t.Fatal("expected failure")
	}
	if got, err := loadRenderCheckpoint(dir, false); err != nil || got != current {
		t.Fatalf("lost checkpoint: %+v %v", got, err)
	}
}

func TestRenderMode(t *testing.T) {
	for _, tc := range []struct {
		boot    bool
		old     string
		targets int
		want    string
	}{
		{true, "same", 0, "bootstrap"}, {false, "", 0, "initial"},
		{false, "old", 1, "repair"}, {false, "old", 0, "repair"},
		{false, "same", 1, "targets"}, {false, "same", 0, "skip"},
	} {
		if got := renderMode(tc.boot, tc.old, "same", tc.targets); got != tc.want {
			t.Errorf("got %s for %+v", got, tc)
		}
	}
}
