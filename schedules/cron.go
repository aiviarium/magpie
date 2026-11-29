package schedules

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Cron is a parsed five-field cron expression: minute, hour, day of
// month, month, day of week. Fields take *, numbers, ranges a-b, lists
// a,b and steps */n or a-b/n; months and days of the week take their
// English three-letter names; day of week 7 is Sunday, like 0. As in
// Vixie cron, when both the day of month and the day of week are
// restricted, a day matching either matches. @yearly (@annually),
// @monthly, @weekly, @daily (@midnight) and @hourly are short for their
// expressions.
type Cron struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
}

var macros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0",
	"@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var monthNames = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseCron parses an expression.
func ParseCron(expr string) (Cron, error) {
	e := strings.TrimSpace(strings.ToLower(expr))
	if m, ok := macros[e]; ok {
		e = m
	}
	f := strings.Fields(e)
	if len(f) != 5 {
		return Cron{}, fmt.Errorf("a cron expression has five fields (minute hour day-of-month month day-of-week), %q has %d", expr, len(f))
	}
	var c Cron
	var err error
	if c.minute, _, err = field(f[0], 0, 59, nil); err != nil {
		return Cron{}, fmt.Errorf("minute: %w", err)
	}
	if c.hour, _, err = field(f[1], 0, 23, nil); err != nil {
		return Cron{}, fmt.Errorf("hour: %w", err)
	}
	if c.dom, c.domStar, err = field(f[2], 1, 31, nil); err != nil {
		return Cron{}, fmt.Errorf("day of month: %w", err)
	}
	if c.month, _, err = field(f[3], 1, 12, monthNames); err != nil {
		return Cron{}, fmt.Errorf("month: %w", err)
	}
	if c.dow, c.dowStar, err = field(f[4], 0, 7, dayNames); err != nil {
		return Cron{}, fmt.Errorf("day of week: %w", err)
	}
	if c.dow&(1<<7) != 0 {
		c.dow = c.dow&^(1<<7) | 1
	}
	return c, nil
}

// field parses one field into a bit set; star reports a field that is *
// (or */1), which leaves the day unrestricted.
func field(s string, lo, hi int, names []string) (set uint64, star bool, err error) {
	num := func(x string) (int, error) {
		for i, n := range names {
			if x == n {
				return i + lo, nil
			}
		}
		n, err := strconv.Atoi(x)
		if err != nil || n < lo || n > hi {
			return 0, fmt.Errorf("%q is not a number from %d to %d", x, lo, hi)
		}
		return n, nil
	}
	star = s == "*" || s == "*/1"
	for _, part := range strings.Split(s, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			if step, err = strconv.Atoi(stepS); err != nil || step < 1 || step > hi {
				return 0, false, fmt.Errorf("%q is not a step", stepS)
			}
		}
		var a, b int
		switch {
		case rng == "*":
			a, b = lo, hi
			if names != nil && hi == 7 {
				b = 6 // */2 over days of the week does not take 7 as well as 0
			}
		case strings.Contains(rng, "-"):
			x, y, _ := strings.Cut(rng, "-")
			if a, err = num(x); err != nil {
				return 0, false, err
			}
			if b, err = num(y); err != nil {
				return 0, false, err
			}
			if b < a {
				return 0, false, fmt.Errorf("the range %q goes backwards", rng)
			}
		default:
			if a, err = num(rng); err != nil {
				return 0, false, err
			}
			b = a
			if hasStep {
				b = hi
			}
		}
		for i := a; i <= b; i += step {
			set |= 1 << uint(i)
		}
	}
	return set, star, nil
}

func (c Cron) day(t time.Time) bool {
	dom := c.dom&(1<<uint(t.Day())) != 0
	dow := c.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dow
	case c.dowStar:
		return dom
	}
	return dom || dow
}

// Next is the first time after t, to the minute, that the expression
// matches in loc; zero when none comes within eight years (as for
// 30 February).
func (c Cron) Next(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	t = t.In(loc).Truncate(time.Minute).Add(time.Minute)
	end := t.AddDate(8, 0, 0)
	for t.Before(end) {
		y, mo, d := t.Date()
		h, mi := t.Hour(), t.Minute()
		switch {
		case c.month&(1<<uint(mo)) == 0:
			t = time.Date(y, mo+1, 1, 0, 0, 0, 0, loc)
		case !c.day(t):
			t = time.Date(y, mo, d+1, 0, 0, 0, 0, loc)
		case c.hour&(1<<uint(h)) == 0:
			n := time.Date(y, mo, d, h+1, 0, 0, 0, loc)
			if !n.After(t) { // a repeated hour at the end of summer time
				n = t.Add(time.Duration(60-mi) * time.Minute)
			}
			t = n
		case c.minute&(1<<uint(mi)) == 0:
			// The next minute set in this hour, or the next hour.
			rest := c.minute >> uint(mi+1) << uint(mi+1)
			if rest == 0 {
				t = t.Add(time.Duration(60-mi) * time.Minute)
			} else {
				t = t.Add(time.Duration(bits.TrailingZeros64(rest)-mi) * time.Minute)
			}
		default:
			return t
		}
	}
	return time.Time{}
}
