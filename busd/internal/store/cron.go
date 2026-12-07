package store

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSpec is a parsed standard 5-field cron expression:
// minute (0-59), hour (0-23), day-of-month (1-31), month (1-12), day-of-week (0-6, 0=Sun, 7=Sun).
type CronSpec struct {
	minute      uint64
	hour        uint32
	dom         uint32
	month       uint16
	dow         uint8
	domWildcard bool
	dowWildcard bool
}

var monthNames = map[string]int{
	"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
	"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

var dowNames = map[string]int{
	"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
}

// ParseCron parses a standard 5-field cron expression.
// Supported per field: *, */n, a, a-b, a-b/n, a/n, comma-separated lists.
// Both "*" and "*/1" are treated as unrestricted wildcards for DOM/DOW semantics.
func ParseCron(expr string) (*CronSpec, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("%w: cron expression must have 5 fields (min hour dom month dow), got %d", ErrInvalidInput, len(fields))
	}

	minMask, _, err := parseCronField(fields[0], 0, 59, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron minute %q: %v", ErrInvalidInput, fields[0], err)
	}
	hourMask, _, err := parseCronField(fields[1], 0, 23, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron hour %q: %v", ErrInvalidInput, fields[1], err)
	}
	domMask, domWild, err := parseCronField(fields[2], 1, 31, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron day-of-month %q: %v", ErrInvalidInput, fields[2], err)
	}
	monthMask, _, err := parseCronField(fields[3], 1, 12, monthNames)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron month %q: %v", ErrInvalidInput, fields[3], err)
	}
	dowMask, dowWild, err := parseCronField(fields[4], 0, 7, dowNames)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron day-of-week %q: %v", ErrInvalidInput, fields[4], err)
	}
	// Normalize Sunday 7 -> 0.
	if dowMask&(1<<7) != 0 {
		dowMask |= 1 << 0
		dowMask &^= 1 << 7
	}

	return &CronSpec{
		minute:      minMask,
		hour:        uint32(hourMask),
		dom:         uint32(domMask),
		month:       uint16(monthMask),
		dow:         uint8(dowMask),
		domWildcard: domWild,
		dowWildcard: dowWild,
	}, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int) (uint64, bool, error) {
	if field == "" {
		return 0, false, fmt.Errorf("empty field")
	}
	isWildcard := false
	var mask uint64
	parts := strings.Split(field, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return 0, false, fmt.Errorf("empty list element")
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			slash := strings.Split(part, "/")
			if len(slash) != 2 {
				return 0, false, fmt.Errorf("invalid step syntax %q", part)
			}
			rangePart = slash[0]
			s, err := strconv.Atoi(slash[1])
			if err != nil || s <= 0 {
				return 0, false, fmt.Errorf("invalid step %q", slash[1])
			}
			step = s
		}

		var start, end int
		switch {
		case rangePart == "*":
			start, end = minVal, maxVal
			if step == 1 {
				isWildcard = true
			}
		case strings.Contains(rangePart, "-"):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 {
				return 0, false, fmt.Errorf("invalid range %q", rangePart)
			}
			var err error
			start, err = parseCronAtom(bounds[0], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			end, err = parseCronAtom(bounds[1], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			if start > end {
				return 0, false, fmt.Errorf("range start %d > end %d", start, end)
			}
		default:
			val, err := parseCronAtom(rangePart, minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			start = val
			if strings.Contains(part, "/") {
				end = maxVal
			} else {
				end = val
			}
		}

		for v := start; v <= end; v += step {
			mask |= 1 << uint(v)
		}
	}
	if mask == 0 {
		return 0, false, fmt.Errorf("field matches no values")
	}
	return mask, isWildcard, nil
}

func parseCronAtom(raw string, minVal, maxVal int, names map[string]int) (int, error) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if names != nil {
		if v, ok := names[upper]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(upper)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, maxVal)
	}
	return v, nil
}

func (c *CronSpec) matchDay(t time.Time) bool {
	domMatch := (c.dom & (1 << uint(t.Day()))) != 0
	dowMatch := (c.dow & (1 << uint(t.Weekday()))) != 0
	if !c.domWildcard && !c.dowWildcard {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

func compareCalendarDate(y1 int, m1 time.Month, d1 int, y2 int, m2 time.Month, d2 int) int {
	if y1 != y2 {
		if y1 < y2 {
			return -1
		}
		return 1
	}
	if m1 != m2 {
		if m1 < m2 {
			return -1
		}
		return 1
	}
	if d1 != d2 {
		if d1 < d2 {
			return -1
		}
		return 1
	}
	return 0
}

// startOfCalendarDay returns the earliest valid wall-clock minute on the normalized
// calendar date (year, month, day) in loc. When a timezone springs forward across 00:00
// (e.g. America/Santiago 2026-09-06 00:00 -> 01:00), Go's time.Date(..., 0, 0, ...)
// resolves to the prior day's 23:00; this helper advances strictly onto the target
// calendar day so day/month skipping can never stall or loop.
func startOfCalendarDay(year int, month time.Month, day int, loc *time.Location) time.Time {
	// Normalize out-of-range month/day (e.g. Dec 32 -> Jan 1 next year) in UTC first.
	wy, wm, wd := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Date()
	cand := time.Date(wy, wm, wd, 0, 0, 0, 0, loc)

	// If midnight does not exist on (wy, wm, wd) due to spring-forward DST, advance onto the target date.
	for compareCalendarDate(cand.Year(), cand.Month(), cand.Day(), wy, wm, wd) < 0 {
		cand = cand.Add(15 * time.Minute)
	}
	// Back up to the exact first valid minute on (wy, wm, wd).
	for {
		prev := cand.Add(-time.Minute)
		if compareCalendarDate(prev.Year(), prev.Month(), prev.Day(), wy, wm, wd) < 0 {
			break
		}
		cand = prev
	}
	return cand
}

// Next computes the earliest timestamp strictly after after that matches c
// in after's Location, safely handling DST spring-forward/fall-back transitions
// with a deterministic search bound of 8 years.
func (c *CronSpec) Next(after time.Time) (time.Time, error) {
	loc := after.Location()
	// Advance to the start of the next whole minute strictly after after.
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	if !t.After(after) {
		t = after.In(loc).Add(time.Minute).Truncate(time.Minute)
	}
	if !t.After(after) {
		t = t.Add(time.Minute)
	}

	limitYear := t.Year() + 8
	const maxSteps = 200000

	for steps := 0; steps < maxSteps && t.Year() <= limitYear; steps++ {
		if (c.month & (1 << uint(t.Month()))) == 0 {
			next := startOfCalendarDay(t.Year(), t.Month()+1, 1, loc)
			if !next.After(t) {
				next = t.Add(time.Hour)
			}
			t = next
			continue
		}
		if !c.matchDay(t) {
			next := startOfCalendarDay(t.Year(), t.Month(), t.Day()+1, loc)
			if !next.After(t) {
				next = t.Add(time.Hour)
			}
			t = next
			continue
		}
		if (c.hour & (1 << uint(t.Hour()))) == 0 {
			next := t.Add(time.Duration(60-t.Minute()) * time.Minute)
			if !next.After(t) {
				next = t.Add(time.Minute)
			}
			t = next
			continue
		}
		if (c.minute & (1 << uint(t.Minute()))) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%w: cron expression has no matching time within 8 years", ErrInvalidInput)
}
