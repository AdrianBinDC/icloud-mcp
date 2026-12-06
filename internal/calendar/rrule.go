package calendar

import (
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
	"github.com/teambition/rrule-go"
)

const maxExpandedInstances = 1000

type expandedEvent struct {
	summary    EventSummary
	sortTime   time.Time
	searchText string
}

// expandCalendarObject extracts and expands all VEVENT instances in obj that intersect
// [windowStart, windowEnd], respecting TZID, EXDATE exclusions, and RECURRENCE-ID overrides.
func expandCalendarObject(obj caldav.CalendarObject, calendarPath, calendarName string, windowStart, windowEnd time.Time) []expandedEvent {
	if obj.Data == nil || obj.Data.Component == nil {
		return nil
	}

	var master *ical.Component
	var overrideComps []*ical.Component
	for _, child := range obj.Data.Children {
		if child.Name != ical.CompEvent {
			continue
		}
		if child.Props.Get(ical.PropRecurrenceID) != nil {
			overrideComps = append(overrideComps, child)
		} else if master == nil {
			master = child
		}
	}

	// Standalone RECURRENCE-ID event(s) with no master VEVENT.
	if master == nil {
		var results []expandedEvent
		for _, ov := range overrideComps {
			start, end, allDay, _, err := extractEventBounds(ov)
			if err != nil {
				continue
			}
			if !overlapsWindow(start, end, windowStart, windowEnd) {
				continue
			}
			recID := formatRecurrenceIDProp(ov.Props.Get(ical.PropRecurrenceID), start.Location(), allDay)
			results = append(results, expandedEvent{
				summary:    componentToSummary(ov, obj.Path, calendarPath, calendarName, start, end, allDay, "", true, recID, true),
				sortTime:   start,
				searchText: buildSearchText(ov),
			})
		}
		return results
	}

	masterStart, masterEnd, allDay, _, err := extractEventBounds(master)
	if err != nil {
		return nil
	}

	rawRRule := propRawValue(master, ical.PropRecurrenceRule)
	if rawRRule == "" {
		if !overlapsWindow(masterStart, masterEnd, windowStart, windowEnd) {
			return nil
		}
		return []expandedEvent{{
			summary:    componentToSummary(master, obj.Path, calendarPath, calendarName, masterStart, masterEnd, allDay, "", false, "", false),
			sortTime:   masterStart,
			searchText: buildSearchText(master),
		}}
	}

	// Index RECURRENCE-ID overrides by normalized recurrence timestamp key.
	type overrideEntry struct {
		comp     *ical.Component
		recID    string
		consumed bool
	}
	overridesByKey := make(map[string]*overrideEntry, len(overrideComps))
	overrideList := make([]*overrideEntry, 0, len(overrideComps))
	for _, ov := range overrideComps {
		entry := &overrideEntry{comp: ov}
		overrideList = append(overrideList, entry)
		if recProp := ov.Props.Get(ical.PropRecurrenceID); recProp != nil {
			recAllDay := isAllDayProp(recProp)
			if recTime, _, parseErr := parsePropDateTime(recProp, masterStart.Location()); parseErr == nil {
				entry.recID = formatEventTime(recTime, recAllDay)
				overridesByKey[recurrenceKey(recTime, allDay)] = entry
			}
		}
	}

	startLoc := masterStart.Location()
	if startLoc == nil {
		startLoc = time.UTC
	}

	ropt, err := rrule.StrToROptionInLocation(rawRRule, startLoc)
	if err != nil {
		// Fall back gracefully to returning the unexpanded master event if RRULE is exotic/unparseable.
		return fallbackMasterEvent(master, obj.Path, calendarPath, calendarName, masterStart, masterEnd, allDay, rawRRule)
	}
	ropt.Dtstart = masterStart
	if !ropt.Until.IsZero() {
		ropt.Until = ropt.Until.In(startLoc)
	}

	rule, err := rrule.NewRRule(*ropt)
	if err != nil {
		return fallbackMasterEvent(master, obj.Path, calendarPath, calendarName, masterStart, masterEnd, allDay, rawRRule)
	}

	set := &rrule.Set{}
	set.RRule(rule)

	excludedKeys := make(map[string]struct{})
	for _, exProp := range master.Props.Values(ical.PropExceptionDates) {
		for _, exTime := range parseMultiDateProp(exProp, startLoc) {
			set.ExDate(exTime.In(startLoc))
			excludedKeys[recurrenceKey(exTime, allDay)] = struct{}{}
		}
	}
	for _, rProp := range master.Props.Values(ical.PropRecurrenceDates) {
		for _, rTime := range parseMultiDateProp(rProp, startLoc) {
			set.RDate(rTime.In(startLoc))
		}
	}

	dur := masterEnd.Sub(masterStart)
	allDaySpanDays := 1
	if allDay {
		days := int(masterEnd.Sub(masterStart).Hours() / 24)
		if days > 0 {
			allDaySpanDays = days
		}
	}

	searchStart := windowStart
	if dur > 0 {
		searchStart = windowStart.Add(-dur)
	}
	occurrences := set.Between(searchStart.In(startLoc), windowEnd.In(startLoc), true)
	if len(occurrences) > maxExpandedInstances {
		occurrences = occurrences[:maxExpandedInstances]
	}

	masterSearch := buildSearchText(master)
	results := make([]expandedEvent, 0, len(occurrences))

	for _, occStart := range occurrences {
		key := recurrenceKey(occStart, allDay)
		if _, excluded := excludedKeys[key]; excluded {
			continue
		}

		if ovEntry, ok := overridesByKey[key]; ok {
			ovEntry.consumed = true
			ovStart, ovEnd, ovAllDay, _, ovErr := extractEventBounds(ovEntry.comp)
			if ovErr != nil {
				continue
			}
			if overlapsWindow(ovStart, ovEnd, windowStart, windowEnd) {
				recID := ovEntry.recID
				if recID == "" {
					recID = formatEventTime(occStart, allDay)
				}
				results = append(results, expandedEvent{
					summary:    componentToSummary(ovEntry.comp, obj.Path, calendarPath, calendarName, ovStart, ovEnd, ovAllDay, rawRRule, true, recID, true),
					sortTime:   ovStart,
					searchText: buildSearchText(ovEntry.comp),
				})
			}
			continue
		}

		var occEnd time.Time
		if allDay {
			occStart = time.Date(occStart.Year(), occStart.Month(), occStart.Day(), 0, 0, 0, 0, time.UTC)
			occEnd = occStart.AddDate(0, 0, allDaySpanDays)
		} else {
			occEnd = occStart.Add(dur)
		}

		if !overlapsWindow(occStart, occEnd, windowStart, windowEnd) {
			continue
		}

		recID := formatEventTime(occStart, allDay)
		results = append(results, expandedEvent{
			summary:    componentToSummary(master, obj.Path, calendarPath, calendarName, occStart, occEnd, allDay, rawRRule, true, recID, false),
			sortTime:   occStart,
			searchText: masterSearch,
		})
	}

	// Include any RECURRENCE-ID override that was rescheduled from outside the window into [windowStart, windowEnd].
	for _, ovEntry := range overrideList {
		if ovEntry.consumed {
			continue
		}
		ovStart, ovEnd, ovAllDay, _, ovErr := extractEventBounds(ovEntry.comp)
		if ovErr != nil {
			continue
		}
		if overlapsWindow(ovStart, ovEnd, windowStart, windowEnd) {
			results = append(results, expandedEvent{
				summary:    componentToSummary(ovEntry.comp, obj.Path, calendarPath, calendarName, ovStart, ovEnd, ovAllDay, rawRRule, true, ovEntry.recID, true),
				sortTime:   ovStart,
				searchText: buildSearchText(ovEntry.comp),
			})
		}
	}

	return results
}

func fallbackMasterEvent(master *ical.Component, eventPath, calendarPath, calendarName string, start, end time.Time, allDay bool, rawRRule string) []expandedEvent {
	return []expandedEvent{{
		summary:    componentToSummary(master, eventPath, calendarPath, calendarName, start, end, allDay, rawRRule, true, formatEventTime(start, allDay), false),
		sortTime:   start,
		searchText: buildSearchText(master),
	}}
}

func formatRecurrenceIDProp(prop *ical.Prop, fallbackLoc *time.Location, fallbackAllDay bool) string {
	if prop == nil {
		return ""
	}
	allDay := isAllDayProp(prop)
	if t, _, err := parsePropDateTime(prop, fallbackLoc); err == nil {
		return formatEventTime(t, allDay)
	}
	if fallbackAllDay {
		return strings.TrimSpace(prop.Value)
	}
	return strings.TrimSpace(prop.Value)
}

func parseMultiDateProp(prop ical.Prop, fallbackLoc *time.Location) []time.Time {
	parts := strings.Split(prop.Value, ",")
	out := make([]time.Time, 0, len(parts))
	for _, raw := range parts {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		single := ical.Prop{
			Name:   prop.Name,
			Params: prop.Params,
			Value:  raw,
		}
		if t, _, err := parsePropDateTime(&single, fallbackLoc); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func recurrenceKey(t time.Time, allDay bool) string {
	if allDay {
		return t.Format("2006-01-02")
	}
	return t.UTC().Truncate(time.Second).Format(icalDateTimeUTCLayout)
}

func overlapsWindow(start, end, windowStart, windowEnd time.Time) bool {
	if end.Equal(start) {
		return !start.Before(windowStart) && !start.After(windowEnd)
	}
	return start.Before(windowEnd) && end.After(windowStart)
}

func buildSearchText(comp *ical.Component) string {
	var parts []string
	if v := propTextValue(comp, ical.PropSummary); v != "" {
		parts = append(parts, v)
	}
	if v := propTextValue(comp, ical.PropDescription); v != "" {
		parts = append(parts, v)
	}
	if v := propTextValue(comp, ical.PropLocation); v != "" {
		parts = append(parts, v)
	}
	for _, att := range extractAttendees(comp) {
		if att.Email != "" {
			parts = append(parts, att.Email)
		}
		if att.Name != "" {
			parts = append(parts, att.Name)
		}
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}
