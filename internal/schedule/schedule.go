// Package schedule computes Once/Cron fire times using robfig/cron and IANA
// time zones.
package schedule

import (
	"errors"
	"fmt"
	"strings"
	"time"

	// Embed the IANA time zone database so time zones work in scratch/distroless images.
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

// CronParser accepts standard 5-field expressions plus descriptors such as
// @hourly, @every 1h.
var CronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ParseCron validates a cron expression and returns the parsed schedule.
func ParseCron(expr string) (cron.Schedule, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, errors.New("cron_expr is empty")
	}
	spec, err := CronParser.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid cron_expr: %w", err)
	}
	return spec, nil
}

// LoadLocation loads an IANA time zone name.
func LoadLocation(tz string) (*time.Location, error) {
	if strings.TrimSpace(tz) == "" {
		return nil, errors.New("timezone is empty")
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return loc, nil
}

// NextCron returns the first fire time strictly after `after`, in the given
// IANA time zone.
func NextCron(expr, tz string, after time.Time) (time.Time, error) {
	spec, err := ParseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := LoadLocation(tz)
	if err != nil {
		return time.Time{}, err
	}
	return spec.Next(after.In(loc)), nil
}
