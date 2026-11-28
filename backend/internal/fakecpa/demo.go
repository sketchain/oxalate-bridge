package fakecpa

import (
	"fmt"
	"time"
)

// DemoProfile shapes one demo account. It is the single source of the demo
// quota figures: cmd/fakecpa reports its unified headers from it and
// `bridge seed-demo` writes the utilization history of the seeded requests
// from the same profile, so the local estimator and the live headers agree.
type DemoProfile struct {
	Tier                 string
	FiveUsed, WeekUsed   float64 // percent
	FiveTotal, WeekTotal float64 // USD per full window
	FiveReset, WeekReset time.Duration
}

// DemoProfiles cover the states the panel shows: plenty of room, above the
// 5-hour watermark (penalized), a full 5-hour window, and a quiet account
// (seed-demo later makes the last one need a new sign-in).
var DemoProfiles = []DemoProfile{
	{Tier: "max20x", FiveUsed: 18, WeekUsed: 32, FiveTotal: 300, WeekTotal: 2500, FiveReset: 3 * time.Hour, WeekReset: 4 * 24 * time.Hour},
	{Tier: "max5x", FiveUsed: 78, WeekUsed: 55, FiveTotal: 160, WeekTotal: 1250, FiveReset: 90 * time.Minute, WeekReset: 2 * 24 * time.Hour},
	{Tier: "max5x", FiveUsed: 100, WeekUsed: 71, FiveTotal: 150, WeekTotal: 1250, FiveReset: 40 * time.Minute, WeekReset: 5 * 24 * time.Hour},
	{Tier: "pro", FiveUsed: 5, WeekUsed: 12, FiveTotal: 30, WeekTotal: 250, FiveReset: 4 * time.Hour, WeekReset: 6 * 24 * time.Hour},
}

// K is the profile's k: week total ÷ 5-hour total.
func (p DemoProfile) K() float64 { return p.WeekTotal / p.FiveTotal }

// DemoProfileFor is the profile of demo instance i (1-based; profiles repeat).
func DemoProfileFor(i int) DemoProfile {
	return DemoProfiles[(max(i, 1)-1)%len(DemoProfiles)]
}

// DemoInstance is the name of demo instance i (1-based).
func DemoInstance(i int) string { return fmt.Sprintf("demo-%d", i) }

// ApplyDemo configures the fake from a demo profile, with resets relative to now.
func (c *CPA) ApplyDemo(p DemoProfile, now time.Time) {
	c.Set(func(c *CPA) {
		c.FiveUsed, c.WeekUsed, c.FiveTotal, c.WeekTotal = p.FiveUsed, p.WeekUsed, p.FiveTotal, p.WeekTotal
		c.FiveReset, c.WeekReset = now.Add(p.FiveReset).Truncate(time.Second), now.Add(p.WeekReset).Truncate(time.Minute)
	})
}
