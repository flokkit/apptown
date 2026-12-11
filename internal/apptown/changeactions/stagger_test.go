package changeactions

import (
	"testing"
	"time"

	"github.com/flokkit/apptown/internal/apptown/schema"
	"github.com/flokkit/apptown/internal/apptown/workflow"
	"github.com/flokkit/apptown/internal/ids/idstest"
)

// Project offsets affect the effective cron, never the declared hour/calendar.
// Fixed identities pin the offset across restarts and future implementations.
func TestStandingSchedulesSpreadProjectMinutes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		project int
		cron    string
	}{{1, "0 6 * * *"}, {2, "50 6 * * *"}} {
		for day := 1; day <= 2; day++ {
			c := firing{projectID: idstest.N(uint64(tc.project)), carried: carried{scheduled: true, standing: &schema.StandingTrigger{Cron: "0 6 * * 1", AggressiveCron: "0 6 * * *"}}}
			ok, err := applyEligibility(&c, workflow.StandingEligibilityResult{Rule: workflow.StandingRevision{RuleID: idstest.N(3)}, Level: "aggressive"})
			if err != nil || !ok || c.trigger.Cron != tc.cron {
				t.Fatalf("project %d: %q, %v", tc.project, c.trigger.Cron, err)
			}
			clock, err := schema.ParseCron(c.trigger.Cron)
			if err != nil {
				t.Fatal(err)
			}
			next := clock.Next(time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC))
			if next.Day() != day || next.Hour() != 6 {
				t.Fatalf("moved outside its declared hour: %s", next)
			}
		}
	}
}

// A time-zone prefix is not the minute field.
func TestStaggeredCronKeepsTimeZonePrefix(t *testing.T) {
	t.Parallel()
	got, err := staggeredCron(idstest.N(2), "CRON_TZ=Australia/Sydney 0 6 * * *")
	if err != nil || got != "CRON_TZ=Australia/Sydney 50 6 * * *" {
		t.Fatalf("%q %v", got, err)
	}
}
