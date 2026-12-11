package dataprotection

import (
	"context"
	"strings"
	"testing"

	"github.com/flokkit/apptown/internal/containerresult/containerresulttest"
	"github.com/flokkit/apptown/internal/deploy/docker"
)

// afterDaemon answers what a release witness asks after a release: where
// the need's data is mounted, its volume ID, and its measure,
// which comes back through the measure's answer file (its stdout lost):
// measureFails exits 2, measureLost leaves no file.
type afterDaemon struct {
	mounts, volumeID, measure string
	measureFails, measureLost bool
}

// client is d with its result reads answered.
func (d afterDaemon) client() docker.Client {
	results := &containerresulttest.Daemon{Answers: func(containerresulttest.Command) (containerresulttest.Answer, bool) {
		switch {
		case d.measureFails:
			return containerresulttest.Answer{Code: 2, Said: "psql: connection refused"}, true
		case d.measureLost:
			return containerresulttest.Answer{}, true
		}
		return containerresulttest.Answer{Answer: []byte(d.measure)}, true
	}}
	return clientFunc(func(req docker.Command) ([]byte, error) {
		if out, err, ok := results.Run(req.Args); ok {
			return out, err
		}
		args := strings.Join(req.Args, " ")
		switch {
		case strings.HasPrefix(args, "inspect") && strings.Contains(args, ".Mounts"):
			return []byte(d.mounts), nil
		case strings.HasPrefix(args, "volume inspect"):
			if strings.Contains(args, ".CreatedAt") {
				return []byte("2026-12-11T00:00:00Z"), nil
			}
			return []byte(d.volumeID + "\n"), nil
		}
		return nil, nil
	})
}

type clientFunc func(docker.Command) ([]byte, error)

func (f clientFunc) Run(_ context.Context, _ string, c docker.Command) ([]byte, error) { return f(c) }

const (
	pgData           = "/var/lib/postgresql/data"
	pgVolume         = "apptown-need-env-shop-main-postgres"
	originalVolumeID = "volume-id"
)

func witnessed(d afterDaemon, synthetic bool, before map[string]int64) *releaseWitness {
	return &releaseWitness{synthetic: synthetic, dk: docker.Scope{Client: d.client()}, needs: []needFacts{{
		need: "postgres", container: "apptown-svc-env-shop-main-postgres", path: pgData, measure: "measure",
		mount: docker.DataMount{Volume: pgVolume, Found: true}, volumeID: originalVolumeID, measures: before,
	}}}
}

// A release's data continuity check: the data stays on the storage it was
// on, and no measure of it falls by more than half from a size worth
// comparing; a deliberate reset of synthetic data is noted, not failed; a
// measure that answered before and cannot be read after is a failure, not
// a pass.
func TestAReleaseWitnessesItsNeedsData(t *testing.T) {
	t.Parallel()
	same := "volume\t" + pgVolume + "\t/x\t" + pgData + "\n"
	before := map[string]int64{"tables": 5, "rows": 120, "bytes": 8 << 20}
	for _, c := range []struct {
		name      string
		d         afterDaemon
		synthetic bool
		before    map[string]int64
		problem   string // "" for none
		note      string
	}{
		{name: "the same data after ctime changed", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measure: "tables 5\nrows 118\nbytes 8388608\n"}, before: before},
		{name: "missing volume label", d: afterDaemon{mounts: same}, before: before, problem: "Release notes v1.0.0-rc.19, 'Label database volumes'"},
		{name: "rows fell", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measure: "tables 5\nrows 3\nbytes 8388608\n"}, before: before, problem: "rows fell from 120 to 3"},
		{name: "tables went", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measure: "tables 0\nrows 0\nbytes 8388608\n"}, before: before, problem: "had 5 tables and now has none"},
		{name: "a small app's churn", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measure: "tables 2\nrows 1\nbytes 900000\n"}, before: map[string]int64{"tables": 2, "rows": 15, "bytes": 900000}},
		{name: "unreadable after", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measureFails: true}, before: before, problem: "could not be read after the release"},
		// Kills: a measure read from what the container printed, which a
		// lost stdout turns into "rows fell".
		{name: "an answer that did not come back", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measureLost: true}, before: before, problem: "could not be read after the release"},
		{name: "on other storage", d: afterDaemon{mounts: "volume\tf0e1d2\t/x\t" + pgData + "\n", volumeID: "replacement-id", measure: "tables 5\nrows 120\nbytes 8388608\n"}, before: before, problem: "was on volume " + pgVolume},
		{name: "the same name, made again", d: afterDaemon{mounts: same, volumeID: "replacement-id", measure: "tables 5\nrows 120\nbytes 8388608\n"}, before: before, problem: "is now on volume " + pgVolume + " (AppTown ID replacement"},
		{name: "a synthetic reset", d: afterDaemon{mounts: same, volumeID: "replacement-id", measure: "tables 0\nrows 0\nbytes 1000\n"}, synthetic: true, before: before, note: "synthetic data was reset"},
		{name: "not measured before", d: afterDaemon{mounts: same, volumeID: originalVolumeID, measure: ""}, before: nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			problems, notes := witnessed(c.d, c.synthetic, c.before).After(context.Background(), []string{"postgres"})
			got := strings.Join(problems, "; ")
			if c.problem == "" && got != "" || c.problem != "" && !strings.Contains(got, c.problem) {
				t.Fatalf("problems %q, want %q", got, c.problem)
			}
			if c.note != "" && !strings.Contains(strings.Join(notes, "; "), c.note) {
				t.Fatalf("notes %q, want %q", notes, c.note)
			}
		})
	}
}

// A need the new release no longer declares is not compared.
func TestANeedNoLongerDeclaredIsNotCompared(t *testing.T) {
	t.Parallel()
	w := witnessed(afterDaemon{mounts: "", measure: ""}, false, map[string]int64{"rows": 500})
	problems, notes := w.After(context.Background(), nil)
	if len(problems) != 0 || !strings.Contains(strings.Join(notes, "; "), "no longer declared") {
		t.Fatalf("problems %q, notes %q", problems, notes)
	}
}

// The daemon's creation timestamp changes during a Docker-folder move; its
// label survives. The witness reads the label and refuses an unavailable ID.
func TestReleaseStorageIdentitySurvivesDockerFolderMove(t *testing.T) {
	for _, identity := range []string{"volume-before", "volume-replaced", ""} {
		dk := docker.Scope{Client: clientFunc(func(req docker.Command) ([]byte, error) {
			line := strings.Join(req.Args, " ")
			if strings.Contains(line, ".Mounts") {
				return []byte("volume\tpg\t/x\t/data\n"), nil
			}
			if strings.Contains(line, ".CreatedAt") {
				return []byte("2026-12-11T00:00:00Z"), nil
			}
			return []byte(identity), nil
		})}
		_, got, err := storageOf(t.Context(), dk, "engine", "/data")
		if identity == "" {
			if err == nil {
				t.Fatal("missing label was treated as continuity")
			}
			continue
		}
		if err != nil || got != identity {
			t.Fatalf("label %q became %q: %v", identity, got, err)
		}
	}
}
