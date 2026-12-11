package diskspace

import (
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

// df's one filesystem line is read as total and free, in bytes, among
// whatever else the command printed; a df that read nothing is an error,
// never an empty disk.
func TestTheDiskIsReadAsDFReportsIt(t *testing.T) {
	t.Parallel()
	d, err := parseDF([]byte("Unable to find image 'busybox' locally\nFilesystem           1024-blocks    Used Available Capacity Mounted on\nrpool/docker         754000000 50000000 704000000   7% /d\n6f515dedc9c260d3\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d.TotalBytes != 754000000<<10 || d.FreeBytes != 704000000<<10 {
		t.Fatalf("disk %+v", d)
	}
	for _, bad := range []string{"df: /d: No such file or directory\n", "Filesystem 1024-blocks Used Available Capacity Mounted on\nx 0 0 0 0% /d\n6f515dedc9c260d3\n"} {
		if _, err := parseDF([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// New work is refused below the floor, 5% of the filesystem but at least
// 1 GiB and at most 20 GiB, and admitted at it; a filesystem not read is refused with the reason;
// advisory warnings are capped and never fall below the refusal floor.
//
// Kills: the floor as 5% alone (a small disk admits work with 250 MiB
// free); as 1 GiB alone (a large disk admits with 1.1 GiB of 2 TiB); the
// 20 GiB cap removed (a 4 TiB disk refuses work with 100 GiB free); a
// refusal at exactly the floor; an unread disk admitted.
func TestNewWorkIsRefusedBelowTheFloorAndWhenUnread(t *testing.T) {
	t.Parallel()
	const gib = int64(1) << 30
	for _, c := range []struct {
		name         string
		s            Space
		refused, low bool
	}{
		{"a small disk above 1 GiB", Space{TotalBytes: 5 * gib, FreeBytes: gib + 1}, false, true},
		{"a small disk at exactly 1 GiB", Space{TotalBytes: 5 * gib, FreeBytes: gib}, false, true},
		{"a small disk below 1 GiB, though over 5%", Space{TotalBytes: 5 * gib, FreeBytes: gib - 1}, true, true},
		{"a mid-size disk at exactly 5%", Space{TotalBytes: 200 * gib, FreeBytes: 10 * gib}, false, true},
		{"a mid-size disk below 5%, though over 1 GiB", Space{TotalBytes: 200 * gib, FreeBytes: 10*gib - 1}, true, true},
		{"a large disk with 20 GiB free, under 5%", Space{TotalBytes: 4096 * gib, FreeBytes: 20 * gib}, false, true},
		{"a large disk below 20 GiB, though over 1 GiB", Space{TotalBytes: 4096 * gib, FreeBytes: 20*gib - 1}, true, true},
		{"a disk between 5% and 10%", Space{TotalBytes: 100 * gib, FreeBytes: 7 * gib}, false, true},
		{"large disk with 40 GiB free", Space{TotalBytes: 4096 * gib, FreeBytes: 40 * gib}, false, true},
		{"large disk below 40 GiB", Space{TotalBytes: 4096 * gib, FreeBytes: 40*gib - 1}, false, true},
		{"large disk at three percent free", Space{TotalBytes: 4096 * gib, FreeBytes: 123 * gib}, false, false},
		{"mid-size disk at warning threshold", Space{TotalBytes: 200 * gib, FreeBytes: 40 * gib}, false, false},
		{"mid-size disk below warning threshold", Space{TotalBytes: 200 * gib, FreeBytes: 40*gib - 1}, false, true},
		{"huge healthy disk without arithmetic overflow", Space{TotalBytes: math.MaxInt64, FreeBytes: math.MaxInt64}, false, false},
	} {
		err := Admit("the disk", c.s, nil)
		if refused := errors.Is(err, ErrRefused); refused != c.refused || c.s.Refuses() != c.refused || c.s.Low() != c.low {
			t.Errorf("%s: refused %v (%v), low %v; want refused %v, low %v", c.name, refused, err, c.s.Low(), c.refused, c.low)
		}
		if c.refused && !strings.Contains(err.Error(), "free of") {
			t.Errorf("%s: the refusal does not say what is free: %v", c.name, err)
		}
	}
	err := Admit("the worker's state folder", Space{}, errors.New("permission denied"))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("an unread disk: %v", err)
	}
	// Adding: what is written must still leave the floor free.
	if err := AdmitAdding("the disk", Space{TotalBytes: 100 * gib, FreeBytes: 10 * gib}, nil, 5*gib); err != nil {
		t.Errorf("5 GiB onto 10 GiB free of 100 GiB was refused: %v", err)
	}
	if err := AdmitAdding("the disk", Space{TotalBytes: 100 * gib, FreeBytes: 10 * gib}, nil, 5*gib+1); !errors.Is(err, ErrRefused) {
		t.Errorf("writing past the floor was admitted: %v", err)
	}
}

// The filesystem this process writes to is read as it is: a size, and
// what is free within it.
func TestTheFilesystemOfAFolderIsRead(t *testing.T) {
	t.Parallel()
	s, err := Statfs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if s.TotalBytes <= 0 || s.FreeBytes < 0 || s.FreeBytes > s.TotalBytes || s.Filesystem == "" {
		t.Errorf("read as %+v", s)
	}
	if _, err := Statfs(os.DevNull + "/absent"); err == nil {
		t.Error("an absent folder was read")
	}
}

func TestFilesystemIdentityAndWarningRule(t *testing.T) {
	if got := filesystemID([2]int32{0x6f515ded, -910008109}); got != "6f515dedc9c260d3" {
		t.Fatalf("fsid halves: %s", got)
	}
	if got := filesystemID([2]int32{}); got != "" {
		t.Fatalf("zero fsid: %s", got)
	}
	for _, id := range []string{"6f515dedc9c260d3", "00000000"} {
		s, err := parseDF([]byte("Filesystem 1024-blocks Used Available Capacity Mounted on\nx 100 10 90 10% /d\n" + id + "\n"))
		want := id
		if id == "00000000" {
			want = ""
		}
		if err != nil || s.Filesystem != want {
			t.Fatalf("df identity: %+v %v", s, err)
		}
		if r := NewReading("disk", "/d", s, nil, time.Now()); r.Filesystem != want {
			t.Fatalf("reading identity: %+v", r)
		}
	}
	for _, c := range []struct{ total, warning int64 }{{5 << 30, 2 << 30}, {20 << 30, 4 << 30}, {494 * (1 << 30) / 10, 494 * (1 << 30) / 10 / 5}, {1573 * (1 << 30) / 10, 1573 * (1 << 30) / 10 / 5}, {719000000000, 100 << 30}, {36 * (1 << 40) / 10, 100 << 30}} {
		if got := (Space{TotalBytes: c.total}).Warning(); got != c.warning {
			t.Errorf("%d bytes: warning %d, want %d", c.total, got, c.warning)
		}
	}
}

// Warning must precede admission pressure on ordinary worker disks.
func TestWarningAtNineteenPercentFree(t *testing.T) {
	t.Parallel()
	s := Space{TotalBytes: 50_000_000_000, FreeBytes: 9_500_000_000}
	if !s.Low() || s.Refuses() {
		t.Fatalf("19%% free: warning=%v refuses=%v", s.Low(), s.Refuses())
	}
	s.FreeBytes = s.Warning()
	if s.Low() {
		t.Fatal("equality must not warn")
	}
	s.TotalBytes = 10 << 40
	if s.Warning() != 100<<30 {
		t.Fatal("warning must be capped")
	}
}
