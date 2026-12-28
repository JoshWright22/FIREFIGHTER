package daemon

import (
	"strings"
	"testing"

	"github.com/JoshWright22/firefighter/internal/policy"
)

func TestAWaitLineSaysWhyAJobIsSpot(t *testing.T) {
	spot := &job{Ticket: &policy.Ticket{Band: policy.BandSpot, Spot: true}}
	if why := blockerText(spot, "waits"); !strings.Contains(why, "sent with --spot") || strings.Contains(why, "budget,") {
		t.Fatalf("it asked for spot: %s", why)
	}
	broke := &job{Ticket: &policy.Ticket{Band: policy.BandSpot}}
	if why := blockerText(broke, "waits"); !strings.Contains(why, "out of budget") || strings.Contains(why, "--spot") {
		t.Fatalf("its project ran out: %s", why)
	}
}
