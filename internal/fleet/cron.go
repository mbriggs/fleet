package fleet

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const maxCronExprLen = 128

// CronSchedule represents a validated 5-field POSIX cron expression:
// minute (0-59), hour (0-23), day-of-month (1-31), month (1-12), day-of-week (0-6, 7=Sun).
type CronSchedule struct {
	minute      uint64
	hour        uint32
	dom         uint32
	month       uint16
	dow         uint8
	domWildcard bool
	dowWildcard bool
}

var monthAliases = map[string]int{
	"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
	"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

var dowAliases = map[string]int{
	"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
}

// ParseCron parses and validates a standard 5-field POSIX cron expression.
// Supports steps (*/4, 1-10/2), lists (0,6), named months/weekdays (SUN, JAN),
// Sunday as 0 or 7, and weekday wrap-around ranges (e.g., 5-7 = Fri, Sat, Sun).
func ParseCron(expr string) (CronSchedule, error) {
	if len(expr) > maxCronExprLen {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("cron expression exceeds %d characters", maxCronExprLen))
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': expected 5 fields", expr))
	}
	minBits, _, err := parseCronField(fields[0], 0, 59, nil, false)
	if err != nil {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': %v", expr, err))
	}
	hourBits, _, err := parseCronField(fields[1], 0, 23, nil, false)
	if err != nil {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': %v", expr, err))
	}
	domBits, domWild, err := parseCronField(fields[2], 1, 31, nil, false)
	if err != nil {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': %v", expr, err))
	}
	monBits, _, err := parseCronField(fields[3], 1, 12, monthAliases, false)
	if err != nil {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': %v", expr, err))
	}
	dowBits, dowWild, err := parseCronField(fields[4], 0, 7, dowAliases, true)
	if err != nil {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("invalid cron expression '%s': %v", expr, err))
	}

	// Fold bit 7 (Sunday alias) into bit 0.
	if dowBits&(1<<7) != 0 {
		dowBits |= 1 << 0
		dowBits &^= 1 << 7
	}

	sched := CronSchedule{
		minute:      minBits,
		hour:        uint32(hourBits),
		dom:         uint32(domBits),
		month:       uint16(monBits),
		dow:         uint8(dowBits),
		domWildcard: domWild,
		dowWildcard: dowWild,
	}
	if _, ok := sched.NextAfter(time.Now()); !ok {
		return CronSchedule{}, InvalidInput(fmt.Sprintf("cron expression '%s' has no upcoming occurrence", expr))
	}
	return sched, nil
}

// ValidateCron validates a 5-field POSIX cron expression.
func ValidateCron(expr string) error {
	_, err := ParseCron(expr)
	return err
}

// NextCronAfter computes the next firing time strictly after `after`, evaluated in the host's
// local timezone and returned in UTC.
func NextCronAfter(expr string, after time.Time) (*time.Time, error) {
	sched, err := ParseCron(expr)
	if err != nil {
		return nil, err
	}
	next, ok := sched.NextAfter(after.In(time.Local))
	if !ok {
		return nil, nil
	}
	utc := next.UTC()
	return &utc, nil
}

// NextAfter returns the earliest time strictly after t matching the schedule in t's timezone.
func (s CronSchedule) NextAfter(t time.Time) (time.Time, bool) {
	loc := t.Location()
	cur := t.Truncate(time.Minute).Add(time.Minute)
	limitYear := cur.Year() + 8 // spans leap years (including Feb 29)

	for cur.Year() <= limitYear {
		if s.month&(1<<uint(cur.Month())) == 0 {
			cur = time.Date(cur.Year(), cur.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.matchesDay(cur) {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if s.hour&(1<<uint(cur.Hour())) == 0 {
			cur = time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if s.minute&(1<<uint(cur.Minute())) == 0 {
			cur = cur.Add(time.Minute)
			continue
		}
		return cur, true
	}
	return time.Time{}, false
}

func (s CronSchedule) matchesDay(t time.Time) bool {
	domMatch := s.dom&(1<<uint(t.Day())) != 0
	dowMatch := s.dow&(1<<uint(t.Weekday())) != 0
	if s.domWildcard && s.dowWildcard {
		return true
	}
	if s.domWildcard {
		return dowMatch
	}
	if s.dowWildcard {
		return domMatch
	}
	// POSIX cron semantics: when both dom and dow are restricted, either match fires.
	return domMatch || dowMatch
}

func parseCronField(field string, minVal, maxVal int, aliases map[string]int, isDow bool) (uint64, bool, error) {
	if field == "*" {
		return bitRange(minVal, maxVal, 1), true, nil
	}
	var bits uint64
	wildcard := false
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return 0, false, fmt.Errorf("empty list element in '%s'", field)
		}
		rangePart, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return 0, false, fmt.Errorf("invalid step '%s'", stepStr)
			}
			step = n
		}
		if rangePart == "*" {
			if !hasStep {
				wildcard = true
			}
			hi := maxVal
			if isDow {
				hi = 6
			}
			bits |= bitRange(minVal, hi, step)
			continue
		}
		loStr, hiStr, hasDash := strings.Cut(rangePart, "-")
		lo, err := parseCronAtom(loStr, minVal, maxVal, aliases)
		if err != nil {
			return 0, false, err
		}
		if !hasDash {
			if hasStep {
				hi := maxVal
				if isDow {
					hi = 6
				}
				bits |= bitRange(lo, hi, step)
			} else {
				bits |= 1 << uint(lo)
			}
			continue
		}
		hi, err := parseCronAtom(hiStr, minVal, maxVal, aliases)
		if err != nil {
			return 0, false, err
		}
		if lo > hi {
			if !isDow {
				return 0, false, fmt.Errorf("range start %d exceeds end %d", lo, hi)
			}
			// Allow weekday wrap-around (e.g., FRI-SUN -> 5..6, 0).
			bits |= bitRange(lo, 6, step)
			bits |= bitRange(0, hi, step)
			continue
		}
		bits |= bitRange(lo, hi, step)
	}
	if bits == 0 {
		return 0, false, fmt.Errorf("empty cron field '%s'", field)
	}
	return bits, wildcard, nil
}

func parseCronAtom(raw string, minVal, maxVal int, aliases map[string]int) (int, error) {
	upper := strings.ToUpper(raw)
	if aliases != nil {
		if v, ok := aliases[upper]; ok {
			return v, nil
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minVal || n > maxVal {
		return 0, fmt.Errorf("value '%s' out of range [%d..%d]", raw, minVal, maxVal)
	}
	return n, nil
}

func bitRange(lo, hi, step int) uint64 {
	var bits uint64
	for v := lo; v <= hi; v += step {
		bits |= 1 << uint(v)
	}
	return bits
}
