// Package cronspec is the one cron dialect the server accepts: the five
// standard fields (minute, hour, day of month, month, day of week) and no
// descriptors, which is what the upstream node-cron schedules use.
package cronspec

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"
)

const fields = cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow

var (
	baseParser = cron.NewParser(fields)
	dowNames   = map[string]uint{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}
)

type parser struct{}

// Parse parses a five-field cron expression, accepting 7 as Sunday in the
// day-of-week field (matching upstream node-cron: pattern-validation.js:74-76).
func (parser) Parse(expression string) (cron.Schedule, error) {
	if (strings.HasPrefix(expression, "TZ=") || strings.HasPrefix(expression, "CRON_TZ=")) && !strings.Contains(expression, " ") {
		return nil, fmt.Errorf("expected exactly 5 fields: %q", expression)
	}
	return baseParser.Parse(normalizeSunday(expression))
}

// Parser returns the five-field schedule parser used across the server.
func Parser() cron.ScheduleParser { return parser{} }

// Parse parses expression using the server's five-field cron dialect.
func Parse(expression string) (cron.Schedule, error) { return Parser().Parse(expression) }

// Validate reports why expression is not a valid five-field cron expression.
func Validate(expression string) error {
	_, err := Parse(expression)
	return err
}

// Valid reports whether expression is a valid five-field cron expression.
func Valid(expression string) bool { return Validate(expression) == nil }

// New returns a scheduler using the server's five-field cron dialect.
func New() *cron.Cron { return cron.New(cron.WithParser(Parser())) }

// normalizeSunday rewrites Sunday = 7 in the 5th (day-of-week) field to 0 so
// robfig/cron/v3 accepts and schedules 0..7 identically to node-cron.
func normalizeSunday(expression string) string {
	var tzPrefix string
	rest := expression
	if strings.HasPrefix(rest, "TZ=") || strings.HasPrefix(rest, "CRON_TZ=") {
		i := strings.Index(rest, " ")
		if i < 0 {
			return expression
		}
		tzPrefix = rest[:i+1]
		rest = strings.TrimSpace(rest[i:])
	}
	parts := strings.Fields(rest)
	if len(parts) != 5 {
		return expression
	}
	dow := normalizeDOW(parts[4])
	if dow == parts[4] {
		return expression
	}
	parts[4] = dow
	return tzPrefix + strings.Join(parts, " ")
}

func normalizeDOW(field string) string {
	items := strings.Split(field, ",")
	changed := false
	for i, item := range items {
		if norm := normalizeDOWItem(item); norm != item {
			items[i] = norm
			changed = true
		}
	}
	if !changed {
		return field
	}
	return strings.Join(items, ",")
}

func normalizeDOWItem(item string) string {
	rangePart, stepPart, hasStep := strings.Cut(item, "/")
	if hasStep && strings.Contains(stepPart, "/") {
		return item
	}
	lowStr, highStr, hasRange := strings.Cut(rangePart, "-")
	if hasRange && strings.Contains(highStr, "-") {
		return item
	}
	if !hasRange {
		val, ok := parseDOWValue(lowStr)
		if !ok || val != 7 {
			return item
		}
		if hasStep {
			return "0-0/" + stepPart
		}
		return "0"
	}
	low, okLow := parseDOWValue(lowStr)
	high, okHigh := parseDOWValue(highStr)
	if !okLow || !okHigh {
		return item
	}
	if low != 7 && high != 7 {
		return item
	}
	if low == 7 && high < 7 {
		return item
	}
	if low == 7 && high == 7 {
		if hasStep {
			return "0-0/" + stepPart
		}
		return "0"
	}
	if !hasStep {
		if low == 6 {
			return "6,0"
		}
		return fmt.Sprintf("%d-6,0", low)
	}
	step, err := strconv.ParseUint(stepPart, 10, 0)
	if err != nil || step == 0 {
		return fmt.Sprintf("%d-6/%s", low, stepPart)
	}
	base := fmt.Sprintf("%d-6/%s", low, stepPart)
	if uint64(7-low)%step == 0 {
		return base + ",0"
	}
	return base
}

func parseDOWValue(s string) (uint, bool) {
	if s == "" {
		return 0, false
	}
	if v, ok := dowNames[strings.ToLower(s)]; ok {
		return v, true
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 8)
	if err != nil || v > 7 {
		return 0, false
	}
	return uint(v), true
}
