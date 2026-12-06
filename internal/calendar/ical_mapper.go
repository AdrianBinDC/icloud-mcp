package calendar

import (
	"fmt"
	"math"
	"net/mail"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
	"github.com/teambition/rrule-go"
)

const (
	icalDateLayout              = "20060102"
	icalDateTimeLayout          = "20060102T150405"
	icalDateTimeUTCLayout       = "20060102T150405Z"
	defaultProdID               = "-//icloud-mcp//EN"
	propAppleStructuredLocation = "X-APPLE-STRUCTURED-LOCATION"
)

// Calendar represents an iCloud CalDAV calendar collection capable of storing VEVENTs.
type Calendar struct {
	Path                  string   `json:"path"`
	Name                  string   `json:"name"`
	Description           string   `json:"description,omitempty"`
	Color                 string   `json:"color,omitempty"`
	ReadOnly              bool     `json:"read_only"`
	SupportedComponentSet []string `json:"supported_component_set,omitempty"`
}

// Attendee represents a calendar event participant.
type Attendee struct {
	Email  string `json:"email"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status,omitempty"`
	Role   string `json:"role,omitempty"`
}

// EventSummary is a concise representation of a single event or expanded recurring instance.
type EventSummary struct {
	EventPath    string `json:"event_path"`
	CalendarPath string `json:"calendar_path"`
	CalendarName string `json:"calendar_name,omitempty"`
	UID          string `json:"uid"`
	Summary      string `json:"summary"`
	Start        string `json:"start"`
	End          string `json:"end"`
	AllDay       bool   `json:"all_day"`
	Location     string `json:"location,omitempty"`
	Status       string `json:"status,omitempty"`
	Transparency string `json:"transparency,omitempty"`
	RRule        string `json:"rrule,omitempty"`
	IsRecurring  bool   `json:"is_recurring"`
	RecurrenceID string `json:"recurrence_id,omitempty"`
	IsOverride   bool   `json:"is_override,omitempty"`
}

// EventOverrideSummary summarizes a RECURRENCE-ID exception VEVENT stored inside a recurring .ics.
type EventOverrideSummary struct {
	RecurrenceID string   `json:"recurrence_id"`
	Summary      string   `json:"summary"`
	Start        string   `json:"start"`
	End          string   `json:"end"`
	AllDay       bool     `json:"all_day"`
	Location     string   `json:"location,omitempty"`
	Description  string   `json:"description,omitempty"`
	Status       string   `json:"status,omitempty"`
	Transparency string   `json:"transparency,omitempty"`
	Alarms       []string `json:"alarms,omitempty"`
	Sequence     int      `json:"sequence"`
}

// EventDetail is the complete representation of a calendar event.
type EventDetail struct {
	EventPath    string                 `json:"event_path"`
	CalendarPath string                 `json:"calendar_path"`
	CalendarName string                 `json:"calendar_name,omitempty"`
	UID          string                 `json:"uid"`
	Summary      string                 `json:"summary"`
	Start        string                 `json:"start"`
	End          string                 `json:"end"`
	AllDay       bool                   `json:"all_day"`
	Timezone     string                 `json:"timezone,omitempty"`
	Location     string                 `json:"location,omitempty"`
	Description  string                 `json:"description,omitempty"`
	URL          string                 `json:"url,omitempty"`
	Status       string                 `json:"status,omitempty"`
	Transparency string                 `json:"transparency,omitempty"`
	Organizer    string                 `json:"organizer,omitempty"`
	Attendees    []Attendee             `json:"attendees,omitempty"`
	RRule        string                 `json:"rrule,omitempty"`
	IsRecurring  bool                   `json:"is_recurring"`
	ExDates      []string               `json:"exdates,omitempty"`
	Overrides    []EventOverrideSummary `json:"overrides,omitempty"`
	Alarms       []string               `json:"alarms,omitempty"`
	Sequence     int                    `json:"sequence"`
	ETag         string                 `json:"etag,omitempty"`
}

func mapCalDAVCalendar(c caldav.Calendar) Calendar {
	var comps []string
	if len(c.SupportedComponentSet) > 0 {
		comps = append([]string(nil), c.SupportedComponentSet...)
	}
	return Calendar{
		Path:                  c.Path,
		Name:                  c.Name,
		Description:           c.Description,
		Color:                 c.Color,
		ReadOnly:              c.ReadOnly,
		SupportedComponentSet: comps,
	}
}

func findMasterEventComponent(cal *ical.Calendar) *ical.Component {
	if cal == nil || cal.Component == nil {
		return nil
	}
	var first *ical.Component
	for _, child := range cal.Children {
		if child.Name != ical.CompEvent {
			continue
		}
		if first == nil {
			first = child
		}
		if child.Props.Get(ical.PropRecurrenceID) == nil {
			return child
		}
	}
	return first
}

func isRecurringCalendar(cal *ical.Calendar) bool {
	if cal == nil || cal.Component == nil {
		return false
	}
	eventCount := 0
	for _, child := range cal.Children {
		if child.Name != ical.CompEvent {
			continue
		}
		eventCount++
		if propRawValue(child, ical.PropRecurrenceRule) != "" ||
			propRawValue(child, ical.PropRecurrenceDates) != "" ||
			child.Props.Get(ical.PropRecurrenceID) != nil {
			return true
		}
	}
	return eventCount > 1
}

func calendarToDetail(cal *ical.Calendar, eventPath, calendarPath, calendarName, etag string) (*EventDetail, error) {
	comp := findMasterEventComponent(cal)
	if comp == nil {
		return nil, fmt.Errorf("calendar object %q contains no VEVENT component", eventPath)
	}
	detail, err := componentToDetail(comp, eventPath, calendarPath, calendarName, etag)
	if err != nil {
		return nil, err
	}
	if isRecurringCalendar(cal) {
		detail.IsRecurring = true
	}

	masterStart, _, masterAllDay, _, boundsErr := extractEventBounds(comp)
	startLoc := time.UTC
	if boundsErr == nil && masterStart.Location() != nil {
		startLoc = masterStart.Location()
	}

	// Extract EXDATEs from master component.
	var exdates []string
	seenEx := make(map[string]struct{})
	for _, exProp := range comp.Props.Values(ical.PropExceptionDates) {
		exAllDay := isAllDayProp(&exProp)
		for _, exTime := range parseMultiDateProp(exProp, startLoc) {
			formatted := formatEventTime(exTime, exAllDay || masterAllDay)
			if _, ok := seenEx[formatted]; !ok {
				seenEx[formatted] = struct{}{}
				exdates = append(exdates, formatted)
			}
		}
	}
	sort.Strings(exdates)
	detail.ExDates = exdates

	// Extract RECURRENCE-ID override VEVENT summaries.
	var overrides []EventOverrideSummary
	for _, child := range cal.Children {
		if child.Name != ical.CompEvent || child == comp {
			continue
		}
		recProp := child.Props.Get(ical.PropRecurrenceID)
		if recProp == nil {
			continue
		}
		ovStart, ovEnd, ovAllDay, _, ovErr := extractEventBounds(child)
		if ovErr != nil {
			continue
		}
		overrides = append(overrides, EventOverrideSummary{
			RecurrenceID: formatRecurrenceIDProp(recProp, startLoc, masterAllDay),
			Summary:      propTextValue(child, ical.PropSummary),
			Start:        formatEventTime(ovStart, ovAllDay),
			End:          formatEventTime(ovEnd, ovAllDay),
			AllDay:       ovAllDay,
			Location:     propTextValue(child, ical.PropLocation),
			Description:  propTextValue(child, ical.PropDescription),
			Status:       propTextValue(child, ical.PropStatus),
			Transparency: propRawValue(child, ical.PropTransparency),
			Alarms:       extractAlarms(child),
			Sequence:     parseSequence(child),
		})
	}
	sort.Slice(overrides, func(i, j int) bool {
		return overrides[i].RecurrenceID < overrides[j].RecurrenceID
	})
	detail.Overrides = overrides

	return detail, nil
}

func componentToDetail(comp *ical.Component, eventPath, calendarPath, calendarName, etag string) (*EventDetail, error) {
	start, end, allDay, tz, err := extractEventBounds(comp)
	if err != nil {
		return nil, err
	}

	rawRRule := propRawValue(comp, ical.PropRecurrenceRule)
	seq := parseSequence(comp)

	detail := &EventDetail{
		EventPath:    eventPath,
		CalendarPath: calendarPath,
		CalendarName: calendarName,
		UID:          propTextValue(comp, ical.PropUID),
		Summary:      propTextValue(comp, ical.PropSummary),
		Start:        formatEventTime(start, allDay),
		End:          formatEventTime(end, allDay),
		AllDay:       allDay,
		Timezone:     tz,
		Location:     propTextValue(comp, ical.PropLocation),
		Description:  propTextValue(comp, ical.PropDescription),
		URL:          propRawValue(comp, ical.PropURL),
		Status:       propTextValue(comp, ical.PropStatus),
		Transparency: propRawValue(comp, ical.PropTransparency),
		Organizer:    extractOrganizer(comp),
		Attendees:    extractAttendees(comp),
		RRule:        rawRRule,
		IsRecurring:  rawRRule != "" || comp.Props.Get(ical.PropRecurrenceID) != nil,
		Alarms:       extractAlarms(comp),
		Sequence:     seq,
		ETag:         etag,
	}
	return detail, nil
}

func componentToSummary(comp *ical.Component, eventPath, calendarPath, calendarName string, start, end time.Time, allDay bool, rruleStr string, isRecurring bool, recurrenceID string, isOverride bool) EventSummary {
	return EventSummary{
		EventPath:    eventPath,
		CalendarPath: calendarPath,
		CalendarName: calendarName,
		UID:          propTextValue(comp, ical.PropUID),
		Summary:      propTextValue(comp, ical.PropSummary),
		Start:        formatEventTime(start, allDay),
		End:          formatEventTime(end, allDay),
		AllDay:       allDay,
		Location:     propTextValue(comp, ical.PropLocation),
		Status:       propTextValue(comp, ical.PropStatus),
		Transparency: propRawValue(comp, ical.PropTransparency),
		RRule:        rruleStr,
		IsRecurring:  isRecurring,
		RecurrenceID: recurrenceID,
		IsOverride:   isOverride,
	}
}

func buildNewCalendarEvent(req CreateEventRequest, uid string, now time.Time) (*ical.Calendar, error) {
	tz := strings.TrimSpace(req.Timezone)
	startTime, _, err := parseInputTime(req.Start, req.AllDay, tz)
	if err != nil {
		return nil, fmt.Errorf("invalid start time %q: %w", req.Start, err)
	}
	endTime, _, err := parseInputTime(req.End, req.AllDay, tz)
	if err != nil {
		return nil, fmt.Errorf("invalid end time %q: %w", req.End, err)
	}
	if req.AllDay && !endTime.After(startTime) {
		if endTime.Equal(startTime) {
			endTime = startTime.AddDate(0, 0, 1)
		} else {
			return nil, fmt.Errorf("end date %q cannot be before start date %q", req.End, req.Start)
		}
	} else if !req.AllDay && endTime.Before(startTime) {
		return nil, fmt.Errorf("end time %q cannot be before start time %q", req.End, req.Start)
	}

	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropProductID, defaultProdID)
	cal.Props.SetText(ical.PropCalendarScale, "GREGORIAN")

	event := ical.NewEvent()
	event.Props.SetText(ical.PropUID, uid)
	setUTCStampProp(event.Component, ical.PropDateTimeStamp, now)
	setUTCStampProp(event.Component, ical.PropCreated, now)
	setUTCStampProp(event.Component, ical.PropLastModified, now)
	event.Props.SetText(ical.PropSummary, req.Summary)
	setEventDateProp(event.Component, ical.PropDateTimeStart, startTime, req.AllDay, tz)
	setEventDateProp(event.Component, ical.PropDateTimeEnd, endTime, req.AllDay, tz)
	setSequenceProp(event.Component, 0)

	if req.Location != "" {
		event.Props.SetText(ical.PropLocation, req.Location)
	}
	if req.Description != "" {
		event.Props.SetText(ical.PropDescription, req.Description)
	}
	if req.URL != "" {
		setRawProp(event.Component, ical.PropURL, strings.TrimSpace(req.URL))
	}
	if strings.TrimSpace(req.Status) != "" {
		status, err := normalizeEventStatus(req.Status)
		if err != nil {
			return nil, err
		}
		setRawProp(event.Component, ical.PropStatus, status)
	}
	if strings.TrimSpace(req.Transparency) != "" {
		transp, err := normalizeTransparency(req.Transparency)
		if err != nil {
			return nil, err
		}
		setRawProp(event.Component, ical.PropTransparency, transp)
	}
	for _, a := range req.Attendees {
		if prop := buildAttendeeProp(a); prop != nil {
			event.Props.Add(prop)
		}
	}
	if strings.TrimSpace(req.RRule) != "" {
		cleaned, err := normalizeAndValidateRRule(req.RRule)
		if err != nil {
			return nil, err
		}
		setRawProp(event.Component, ical.PropRecurrenceRule, cleaned)
	}
	alarmMins, setAlarms, err := resolveReminderInputs(req.ReminderMinutes, req.ReminderMinutesList)
	if err != nil {
		return nil, err
	}
	if setAlarms {
		for _, mins := range alarmMins {
			event.Children = append(event.Children, buildDisplayAlarm(mins))
		}
	}

	cal.Children = append(cal.Children, event.Component)
	return cal, nil
}

// patchCalendarEvent mutates only the explicitly provided fields of the master VEVENT
// in cal while preserving all untouched properties (e.g. X-APPLE-STRUCTURED-LOCATION
// when location is untouched, unknown X-* properties, UID, ORGANIZER, etc.),
// incrementing SEQUENCE, and updating DTSTAMP and LAST-MODIFIED.
func patchCalendarEvent(cal *ical.Calendar, req UpdateEventRequest, now time.Time) error {
	comp := findMasterEventComponent(cal)
	if comp == nil {
		return fmt.Errorf("calendar object %q contains no VEVENT component", req.EventPath)
	}
	return patchEventComponent(comp, req, now)
}

// patchEventInstance applies a single-occurrence patch by creating or updating a
// RECURRENCE-ID override VEVENT inside cal without mutating the master series RRULE.
func patchEventInstance(cal *ical.Calendar, req UpdateEventRequest, now time.Time) error {
	if req.RRule != nil {
		return fmt.Errorf("cannot modify rrule when updating a single recurrence_id instance; omit recurrence_id to edit the series")
	}

	master := findMasterEventComponent(cal)
	if master == nil {
		return fmt.Errorf("calendar object %q contains no VEVENT component", req.EventPath)
	}

	// Handle standalone RECURRENCE-ID object with no master VEVENT.
	if master.Props.Get(ical.PropRecurrenceID) != nil {
		masterStart, _, masterAllDay, _, err := extractEventBounds(master)
		if err != nil {
			return err
		}
		recTime, _, err := parseInputTime(req.RecurrenceID, masterAllDay, timezoneFromTime(masterStart))
		if err != nil {
			return fmt.Errorf("invalid recurrence_id %q: %w", req.RecurrenceID, err)
		}
		targetKey := recurrenceKey(recTime, masterAllDay)
		for _, child := range cal.Children {
			if child.Name != ical.CompEvent {
				continue
			}
			if recProp := child.Props.Get(ical.PropRecurrenceID); recProp != nil {
				if existingRec, _, parseErr := parsePropDateTime(recProp, masterStart.Location()); parseErr == nil {
					if recurrenceKey(existingRec, masterAllDay) == targetKey {
						return patchEventComponent(child, req, now)
					}
				}
			}
		}
		return fmt.Errorf("recurrence_id %q not found in standalone override event", req.RecurrenceID)
	}

	if !isRecurringCalendar(cal) {
		return fmt.Errorf("cannot use recurrence_id on non-recurring event %q", req.EventPath)
	}

	masterStart, masterEnd, masterAllDay, masterTZ, err := extractEventBounds(master)
	if err != nil {
		return fmt.Errorf("read master event bounds: %w", err)
	}
	effectiveTZ := masterTZ
	if effectiveTZ == "UTC" {
		effectiveTZ = ""
	}
	recTime, _, err := parseInputTime(req.RecurrenceID, masterAllDay, effectiveTZ)
	if err != nil {
		return fmt.Errorf("invalid recurrence_id %q: %w", req.RecurrenceID, err)
	}
	targetKey := recurrenceKey(recTime, masterAllDay)

	masterSeq := parseSequence(master)

	// Reuse existing RECURRENCE-ID override VEVENT if present.
	for _, child := range cal.Children {
		if child.Name != ical.CompEvent || child == master {
			continue
		}
		if recProp := child.Props.Get(ical.PropRecurrenceID); recProp != nil {
			if existingRec, _, parseErr := parsePropDateTime(recProp, masterStart.Location()); parseErr == nil {
				if recurrenceKey(existingRec, masterAllDay) == targetKey {
					// Per RFC 5545 §3.8.7.4, per-instance overrides maintain and increment
					// their own SEQUENCE (exposed in EventDetail.Overrides[].Sequence) without
					// mutating the untouched master VEVENT's SEQUENCE. Advance monotonically
					// to max(masterSeq, overrideSeq) + 1.
					if parseSequence(child) < masterSeq {
						setSequenceProp(child, masterSeq)
					}
					return patchEventComponent(child, req, now)
				}
			}
		}
	}

	// Otherwise clone master into a brand-new RECURRENCE-ID override VEVENT.
	override := cloneComponent(master)
	override.Props.Del(ical.PropRecurrenceRule)
	override.Props.Del(ical.PropExceptionDates)
	override.Props.Del(ical.PropRecurrenceDates)
	override.Props.Del(ical.PropDuration)

	setEventDateProp(override, ical.PropRecurrenceID, recTime, masterAllDay, effectiveTZ)

	var occEnd time.Time
	if masterAllDay {
		spanDays := int(math.Round(masterEnd.Sub(masterStart).Hours() / 24))
		if spanDays < 1 {
			spanDays = 1
		}
		occEnd = recTime.AddDate(0, 0, spanDays)
	} else {
		occEnd = recTime.Add(masterEnd.Sub(masterStart))
	}
	setEventDateProp(override, ical.PropDateTimeStart, recTime, masterAllDay, effectiveTZ)
	setEventDateProp(override, ical.PropDateTimeEnd, occEnd, masterAllDay, effectiveTZ)

	// Per RFC 5545 §3.8.7.4, the new override maintains and increments its own SEQUENCE
	// (exposed in EventDetail.Overrides[].Sequence) without mutating the untouched master
	// VEVENT's SEQUENCE. Ensure it advances monotonically to max(masterSeq, overrideSeq) + 1.
	if parseSequence(override) < masterSeq {
		setSequenceProp(override, masterSeq)
	}
	if err := patchEventComponent(override, req, now); err != nil {
		return err
	}
	cal.Children = append(cal.Children, override)
	return nil
}

func patchEventComponent(comp *ical.Component, req UpdateEventRequest, now time.Time) error {
	if req.Summary != nil {
		comp.Props.SetText(ical.PropSummary, *req.Summary)
	}
	if req.Location != nil {
		// Changing or clearing location invalidates any stale Apple map pin coordinates.
		comp.Props.Del(propAppleStructuredLocation)
		if *req.Location == "" {
			comp.Props.Del(ical.PropLocation)
		} else {
			comp.Props.SetText(ical.PropLocation, *req.Location)
		}
	}
	if req.Description != nil {
		if *req.Description == "" {
			comp.Props.Del(ical.PropDescription)
		} else {
			comp.Props.SetText(ical.PropDescription, *req.Description)
		}
	}
	if req.URL != nil {
		if strings.TrimSpace(*req.URL) == "" {
			comp.Props.Del(ical.PropURL)
		} else {
			setRawProp(comp, ical.PropURL, strings.TrimSpace(*req.URL))
		}
	}
	if req.Status != nil {
		if strings.TrimSpace(*req.Status) == "" {
			comp.Props.Del(ical.PropStatus)
		} else {
			status, err := normalizeEventStatus(*req.Status)
			if err != nil {
				return err
			}
			setRawProp(comp, ical.PropStatus, status)
		}
	}
	if req.Transparency != nil {
		if strings.TrimSpace(*req.Transparency) == "" {
			comp.Props.Del(ical.PropTransparency)
		} else {
			transp, err := normalizeTransparency(*req.Transparency)
			if err != nil {
				return err
			}
			setRawProp(comp, ical.PropTransparency, transp)
		}
	}

	if req.Start != nil || req.End != nil || req.AllDay != nil || req.Timezone != nil {
		existingStart, existingEnd, existingAllDay, existingTZ, err := extractEventBounds(comp)
		if err != nil {
			return fmt.Errorf("read existing event times: %w", err)
		}
		existingDur := existingEnd.Sub(existingStart)

		targetAllDay := existingAllDay
		if req.AllDay != nil {
			targetAllDay = *req.AllDay
		}

		targetTZ := existingTZ
		if targetTZ == "UTC" {
			targetTZ = ""
		}
		if req.Timezone != nil {
			targetTZ = strings.TrimSpace(*req.Timezone)
		}
		if targetAllDay {
			targetTZ = ""
		}

		var targetLoc *time.Location
		if targetTZ != "" {
			loc, locErr := time.LoadLocation(targetTZ)
			if locErr != nil {
				return fmt.Errorf("invalid timezone %q: %w", targetTZ, locErr)
			}
			targetLoc = loc
		}

		newStart := existingStart
		if req.Start != nil {
			parsed, _, parseErr := parseInputTime(*req.Start, targetAllDay, targetTZ)
			if parseErr != nil {
				return fmt.Errorf("invalid start time %q: %w", *req.Start, parseErr)
			}
			newStart = parsed
		} else if targetLoc != nil {
			newStart = existingStart.In(targetLoc)
		} else if !targetAllDay && req.Timezone != nil && targetTZ == "" {
			newStart = existingStart.UTC()
		}

		newEnd := existingEnd
		if req.End != nil {
			parsed, _, parseErr := parseInputTime(*req.End, targetAllDay, targetTZ)
			if parseErr != nil {
				return fmt.Errorf("invalid end time %q: %w", *req.End, parseErr)
			}
			newEnd = parsed
		} else if req.Start != nil && existingDur > 0 {
			if targetAllDay {
				spanDays := int(math.Round(existingDur.Hours() / 24))
				if spanDays < 1 {
					spanDays = 1
				}
				newEnd = newStart.AddDate(0, 0, spanDays)
			} else {
				newEnd = newStart.Add(existingDur)
			}
		} else if targetLoc != nil {
			newEnd = existingEnd.In(targetLoc)
		} else if !targetAllDay && req.Timezone != nil && targetTZ == "" {
			newEnd = existingEnd.UTC()
		}

		if targetAllDay {
			newStart = time.Date(newStart.Year(), newStart.Month(), newStart.Day(), 0, 0, 0, 0, time.UTC)
			newEnd = time.Date(newEnd.Year(), newEnd.Month(), newEnd.Day(), 0, 0, 0, 0, time.UTC)
			if newEnd.Equal(newStart) {
				newEnd = newStart.AddDate(0, 0, 1)
			} else if newEnd.Before(newStart) {
				return fmt.Errorf("end date cannot be before start date")
			}
		} else if newEnd.Before(newStart) {
			return fmt.Errorf("end time cannot be before start time")
		}

		setEventDateProp(comp, ical.PropDateTimeStart, newStart, targetAllDay, targetTZ)
		setEventDateProp(comp, ical.PropDateTimeEnd, newEnd, targetAllDay, targetTZ)
		comp.Props.Del(ical.PropDuration)
	}

	// Slice patch semantics: nil = leave unchanged, non-nil empty = clear, non-empty = replace.
	if req.Attendees != nil {
		comp.Props.Del(ical.PropAttendee)
		for _, a := range req.Attendees {
			if prop := buildAttendeeProp(a); prop != nil {
				comp.Props.Add(prop)
			}
		}
	}

	if req.RRule != nil {
		if strings.TrimSpace(*req.RRule) == "" {
			comp.Props.Del(ical.PropRecurrenceRule)
		} else {
			cleaned, err := normalizeAndValidateRRule(*req.RRule)
			if err != nil {
				return err
			}
			setRawProp(comp, ical.PropRecurrenceRule, cleaned)
		}
	}

	alarmMins, setAlarms, err := resolveReminderInputs(req.ReminderMinutes, req.ReminderMinutesList)
	if err != nil {
		return err
	}
	if setAlarms {
		kept := make([]*ical.Component, 0, len(comp.Children)+len(alarmMins))
		for _, child := range comp.Children {
			if child.Name != ical.CompAlarm {
				kept = append(kept, child)
			}
		}
		for _, mins := range alarmMins {
			kept = append(kept, buildDisplayAlarm(mins))
		}
		comp.Children = kept
	}

	incrementSequence(comp)
	setUTCStampProp(comp, ical.PropDateTimeStamp, now)
	setUTCStampProp(comp, ical.PropLastModified, now)

	return nil
}

// excludeEventInstance cancels a single occurrence of a recurring event by removing any
// matching RECURRENCE-ID override VEVENT and adding an EXDATE to the master VEVENT.
// If the object consists solely of standalone override VEVENT(s) and none remain,
// deleteWholeObject is returned as true.
func excludeEventInstance(cal *ical.Calendar, rawRecurrenceID string, now time.Time) (deleteWholeObject bool, resolvedRecID string, err error) {
	master := findMasterEventComponent(cal)
	if master == nil {
		return false, "", fmt.Errorf("calendar object contains no VEVENT component")
	}

	// Standalone RECURRENCE-ID object with no master VEVENT.
	if master.Props.Get(ical.PropRecurrenceID) != nil {
		masterStart, _, masterAllDay, _, bErr := extractEventBounds(master)
		if bErr != nil {
			return false, "", bErr
		}
		recTime, _, parseErr := parseInputTime(rawRecurrenceID, masterAllDay, timezoneFromTime(masterStart))
		if parseErr != nil {
			return false, "", fmt.Errorf("invalid recurrence_id %q: %w", rawRecurrenceID, parseErr)
		}
		targetKey := recurrenceKey(recTime, masterAllDay)
		kept := make([]*ical.Component, 0, len(cal.Children))
		removed := false
		remainingEvents := 0
		for _, child := range cal.Children {
			if child.Name == ical.CompEvent {
				if recProp := child.Props.Get(ical.PropRecurrenceID); recProp != nil {
					if existingRec, _, eErr := parsePropDateTime(recProp, masterStart.Location()); eErr == nil && recurrenceKey(existingRec, masterAllDay) == targetKey {
						removed = true
						continue
					}
				}
				remainingEvents++
			}
			kept = append(kept, child)
		}
		if !removed {
			return false, "", fmt.Errorf("recurrence_id %q not found in event", rawRecurrenceID)
		}
		cal.Children = kept
		return remainingEvents == 0, formatEventTime(recTime, masterAllDay), nil
	}

	if !isRecurringCalendar(cal) {
		return false, "", fmt.Errorf("event is not recurring; omit recurrence_id to delete it")
	}

	masterStart, _, masterAllDay, masterTZ, err := extractEventBounds(master)
	if err != nil {
		return false, "", fmt.Errorf("read master event bounds: %w", err)
	}
	effectiveTZ := masterTZ
	if effectiveTZ == "UTC" {
		effectiveTZ = ""
	}
	recTime, _, err := parseInputTime(rawRecurrenceID, masterAllDay, effectiveTZ)
	if err != nil {
		return false, "", fmt.Errorf("invalid recurrence_id %q: %w", rawRecurrenceID, err)
	}
	targetKey := recurrenceKey(recTime, masterAllDay)

	// Remove any matching RECURRENCE-ID override VEVENT.
	kept := make([]*ical.Component, 0, len(cal.Children))
	for _, child := range cal.Children {
		if child.Name == ical.CompEvent && child != master {
			if recProp := child.Props.Get(ical.PropRecurrenceID); recProp != nil {
				if existingRec, _, eErr := parsePropDateTime(recProp, masterStart.Location()); eErr == nil && recurrenceKey(existingRec, masterAllDay) == targetKey {
					continue
				}
			}
		}
		kept = append(kept, child)
	}
	cal.Children = kept

	// Add EXDATE on master if not already excluded.
	alreadyExcluded := false
	for _, exProp := range master.Props.Values(ical.PropExceptionDates) {
		for _, exTime := range parseMultiDateProp(exProp, masterStart.Location()) {
			if recurrenceKey(exTime, masterAllDay) == targetKey {
				alreadyExcluded = true
				break
			}
		}
		if alreadyExcluded {
			break
		}
	}
	if !alreadyExcluded {
		exProp := buildEventDateProp(ical.PropExceptionDates, recTime, masterAllDay, effectiveTZ)
		master.Props.Add(exProp)
	}

	incrementSequence(master)
	setUTCStampProp(master, ical.PropDateTimeStamp, now)
	setUTCStampProp(master, ical.PropLastModified, now)

	return false, formatEventTime(recTime, masterAllDay), nil
}

// updateAttendeePartStat updates PARTSTAT for the first ATTENDEE matching one of
// candidateEmails on the target VEVENT (master, or a RECURRENCE-ID override when
// rawRecurrenceID is non-empty).
func updateAttendeePartStat(cal *ical.Calendar, candidateEmails []string, partstat string, rawRecurrenceID string, now time.Time) (matchedEmail string, resolvedRecID string, err error) {
	master := findMasterEventComponent(cal)
	if master == nil {
		return "", "", fmt.Errorf("calendar object contains no VEVENT component")
	}

	target := master
	if strings.TrimSpace(rawRecurrenceID) != "" {
		masterStart, masterEnd, masterAllDay, masterTZ, bErr := extractEventBounds(master)
		if bErr != nil {
			return "", "", bErr
		}
		effectiveTZ := masterTZ
		if effectiveTZ == "UTC" {
			effectiveTZ = ""
		}
		recTime, _, parseErr := parseInputTime(rawRecurrenceID, masterAllDay, effectiveTZ)
		if parseErr != nil {
			return "", "", fmt.Errorf("invalid recurrence_id %q: %w", rawRecurrenceID, parseErr)
		}
		targetKey := recurrenceKey(recTime, masterAllDay)
		resolvedRecID = formatEventTime(recTime, masterAllDay)

		var found *ical.Component
		for _, child := range cal.Children {
			if child.Name != ical.CompEvent {
				continue
			}
			if recProp := child.Props.Get(ical.PropRecurrenceID); recProp != nil {
				if existingRec, _, eErr := parsePropDateTime(recProp, masterStart.Location()); eErr == nil && recurrenceKey(existingRec, masterAllDay) == targetKey {
					found = child
					break
				}
			}
		}
		if found != nil {
			target = found
		} else {
			if master.Props.Get(ical.PropRecurrenceID) != nil || !isRecurringCalendar(cal) {
				return "", "", fmt.Errorf("recurrence_id %q not found on event", rawRecurrenceID)
			}
			override := cloneComponent(master)
			override.Props.Del(ical.PropRecurrenceRule)
			override.Props.Del(ical.PropExceptionDates)
			override.Props.Del(ical.PropRecurrenceDates)
			override.Props.Del(ical.PropDuration)
			setEventDateProp(override, ical.PropRecurrenceID, recTime, masterAllDay, effectiveTZ)
			var occEnd time.Time
			if masterAllDay {
				spanDays := int(math.Round(masterEnd.Sub(masterStart).Hours() / 24))
				if spanDays < 1 {
					spanDays = 1
				}
				occEnd = recTime.AddDate(0, 0, spanDays)
			} else {
				occEnd = recTime.Add(masterEnd.Sub(masterStart))
			}
			setEventDateProp(override, ical.PropDateTimeStart, recTime, masterAllDay, effectiveTZ)
			setEventDateProp(override, ical.PropDateTimeEnd, occEnd, masterAllDay, effectiveTZ)
			cal.Children = append(cal.Children, override)
			target = override
		}
	}

	candidates := make(map[string]struct{}, len(candidateEmails))
	for _, email := range candidateEmails {
		e := strings.ToLower(strings.TrimSpace(stripMailto(email)))
		if e != "" {
			candidates[e] = struct{}{}
		}
	}

	existingAttendees := target.Props.Values(ical.PropAttendee)
	if len(existingAttendees) == 0 {
		return "", resolvedRecID, fmt.Errorf("event has no attendees to respond as")
	}

	rebuilt := make([]*ical.Prop, 0, len(existingAttendees))
	presentEmails := make([]string, 0, len(existingAttendees))
	for _, p := range existingAttendees {
		cloned := cloneProp(p)
		email := stripMailto(cloned.Value)
		if email != "" {
			presentEmails = append(presentEmails, email)
		}
		if matchedEmail == "" {
			if _, ok := candidates[strings.ToLower(email)]; ok {
				cloned.Params.Set(ical.ParamParticipationStatus, partstat)
				matchedEmail = email
			}
		}
		rebuilt = append(rebuilt, cloned)
	}

	if matchedEmail == "" {
		return "", resolvedRecID, fmt.Errorf("none of the configured emails matched an attendee on this event (attendees present: %s); pass attendee_email explicitly if invited via an alias", strings.Join(presentEmails, ", "))
	}

	target.Props.Del(ical.PropAttendee)
	for _, p := range rebuilt {
		target.Props.Add(p)
	}
	setUTCStampProp(target, ical.PropDateTimeStamp, now)
	setUTCStampProp(target, ical.PropLastModified, now)

	return matchedEmail, resolvedRecID, nil
}

func parseSequence(comp *ical.Component) int {
	if comp == nil {
		return 0
	}
	if seqProp := comp.Props.Get(ical.PropSequence); seqProp != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(seqProp.Value)); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

func incrementSequence(comp *ical.Component) {
	setSequenceProp(comp, parseSequence(comp)+1)
}

// reassignCalendarUID updates UID on every VEVENT component in cal (master and any
// RECURRENCE-ID overrides) to newUID so master and overrides stay linked under the
// same new UID while preserving all other properties and subcomponents
// (X-APPLE-STRUCTURED-LOCATION, X-*, VALARM, ATTENDEE, RRULE, EXDATE, RECURRENCE-ID, etc.).
func reassignCalendarUID(cal *ical.Calendar, newUID string) {
	if cal == nil || cal.Component == nil {
		return
	}
	for _, child := range cal.Children {
		if child == nil || child.Name != ical.CompEvent {
			continue
		}
		child.Props.SetText(ical.PropUID, newUID)
	}
}

func cloneComponent(src *ical.Component) *ical.Component {
	if src == nil {
		return nil
	}
	dst := ical.NewComponent(src.Name)
	for _, props := range src.Props {
		for _, p := range props {
			dst.Props.Add(cloneProp(p))
		}
	}
	if len(src.Children) > 0 {
		dst.Children = make([]*ical.Component, 0, len(src.Children))
		for _, child := range src.Children {
			dst.Children = append(dst.Children, cloneComponent(child))
		}
	}
	return dst
}

func cloneProp(p ical.Prop) *ical.Prop {
	cp := ical.NewProp(p.Name)
	cp.Value = p.Value
	if len(p.Params) > 0 {
		cp.Params = make(ical.Params, len(p.Params))
		for k, vals := range p.Params {
			cp.Params[k] = append([]string(nil), vals...)
		}
	}
	return cp
}

func timezoneFromTime(t time.Time) string {
	if t.Location() == nil || t.Location() == time.UTC {
		return ""
	}
	name := t.Location().String()
	if name == "UTC" || name == "Local" {
		return ""
	}
	return name
}

func normalizeEventStatus(raw string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CONFIRMED", "TENTATIVE", "CANCELLED":
		return strings.ToUpper(strings.TrimSpace(raw)), nil
	default:
		return "", fmt.Errorf("invalid status %q: must be CONFIRMED, TENTATIVE, or CANCELLED", raw)
	}
}

func normalizeTransparency(raw string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "OPAQUE", "BUSY":
		return "OPAQUE", nil
	case "TRANSPARENT", "FREE":
		return "TRANSPARENT", nil
	default:
		return "", fmt.Errorf("invalid transparency %q: must be OPAQUE (busy) or TRANSPARENT (free)", raw)
	}
}

func normalizePartStatResponse(raw string) (canonicalResponse string, partstat string, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accepted", "accept":
		return "accepted", "ACCEPTED", nil
	case "declined", "decline":
		return "declined", "DECLINED", nil
	case "tentative", "maybe":
		return "tentative", "TENTATIVE", nil
	default:
		return "", "", fmt.Errorf("invalid response %q: must be accepted, declined, or tentative", raw)
	}
}

func resolveReminderInputs(single *int, list []int) (minutes []int, setAlarms bool, err error) {
	if single != nil && list != nil {
		return nil, false, fmt.Errorf("specify either reminder_minutes or reminder_minutes_list, not both")
	}
	if single != nil {
		if *single < 0 {
			return nil, true, nil
		}
		return []int{*single}, true, nil
	}
	if list != nil {
		seen := make(map[int]struct{}, len(list))
		out := make([]int, 0, len(list))
		for _, m := range list {
			if m < 0 {
				return nil, false, fmt.Errorf("invalid reminder_minutes_list entry %d: must be >= 0 (pass empty array [] to clear reminders)", m)
			}
			if _, ok := seen[m]; !ok {
				seen[m] = struct{}{}
				out = append(out, m)
			}
		}
		return out, true, nil
	}
	return nil, false, nil
}

func extractEventBounds(comp *ical.Component) (start, end time.Time, allDay bool, timezone string, err error) {
	startProp := comp.Props.Get(ical.PropDateTimeStart)
	if startProp == nil {
		return time.Time{}, time.Time{}, false, "", fmt.Errorf("VEVENT missing DTSTART")
	}

	allDay = isAllDayProp(startProp)
	start, startLoc, err := parsePropDateTime(startProp, time.UTC)
	if err != nil {
		return time.Time{}, time.Time{}, false, "", fmt.Errorf("parse DTSTART %q: %w", startProp.Value, err)
	}

	if !allDay {
		if tzid := startProp.Params.Get(ical.ParamTimezoneID); tzid != "" {
			timezone = tzid
		} else if strings.HasSuffix(startProp.Value, "Z") {
			timezone = "UTC"
		}
	}

	if endProp := comp.Props.Get(ical.PropDateTimeEnd); endProp != nil {
		parsedEnd, _, endErr := parsePropDateTime(endProp, startLoc)
		if endErr != nil {
			return time.Time{}, time.Time{}, false, "", fmt.Errorf("parse DTEND %q: %w", endProp.Value, endErr)
		}
		end = parsedEnd
	} else if durProp := comp.Props.Get(ical.PropDuration); durProp != nil {
		if dur, durErr := durProp.Duration(); durErr == nil {
			end = start.Add(dur)
		} else {
			end = start
		}
	} else if allDay {
		end = start.AddDate(0, 0, 1)
	} else {
		end = start
	}

	return start, end, allDay, timezone, nil
}

func isAllDayProp(prop *ical.Prop) bool {
	if prop == nil {
		return false
	}
	if prop.ValueType() == ical.ValueDate {
		return true
	}
	return prop.ValueType() == ical.ValueDefault && len(strings.TrimSpace(prop.Value)) == len(icalDateLayout)
}

func parsePropDateTime(prop *ical.Prop, fallbackLoc *time.Location) (time.Time, *time.Location, error) {
	if fallbackLoc == nil {
		fallbackLoc = time.UTC
	}
	val := strings.TrimSpace(prop.Value)
	if isAllDayProp(prop) {
		t, err := time.ParseInLocation(icalDateLayout, val, time.UTC)
		return t, time.UTC, err
	}
	if strings.HasSuffix(val, "Z") {
		t, err := time.ParseInLocation(icalDateTimeUTCLayout, val, time.UTC)
		return t, time.UTC, err
	}
	loc := fallbackLoc
	if tzid := strings.TrimSpace(prop.Params.Get(ical.ParamTimezoneID)); tzid != "" {
		loaded, err := time.LoadLocation(tzid)
		if err == nil {
			loc = loaded
		}
	}
	t, err := time.ParseInLocation(icalDateTimeLayout, val, loc)
	return t, loc, err
}

func parseInputTime(raw string, allDay bool, timezone string) (time.Time, *time.Location, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil, fmt.Errorf("empty timestamp")
	}

	var loc *time.Location
	if timezone != "" {
		loaded, err := time.LoadLocation(timezone)
		if err != nil {
			return time.Time{}, nil, fmt.Errorf("unknown timezone %q: %w", timezone, err)
		}
		loc = loaded
	}

	if allDay {
		if t, err := time.Parse("2006-01-02", raw); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), time.UTC, nil
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), time.UTC, nil
		}
		return time.Time{}, nil, fmt.Errorf("expected YYYY-MM-DD or RFC3339 date")
	}

	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			if loc != nil {
				return t.In(loc), loc, nil
			}
			return t.UTC(), time.UTC, nil
		}
	}

	parseLoc := time.UTC
	if loc != nil {
		parseLoc = loc
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, raw, parseLoc); err == nil {
			return t, parseLoc, nil
		}
	}
	return time.Time{}, nil, fmt.Errorf("expected RFC3339 or ISO-8601 timestamp")
}

func formatEventTime(t time.Time, allDay bool) string {
	if allDay {
		return t.Format("2006-01-02")
	}
	return t.Format(time.RFC3339)
}

func buildEventDateProp(propName string, t time.Time, allDay bool, timezone string) *ical.Prop {
	prop := ical.NewProp(propName)
	if allDay {
		prop.SetDate(t)
	} else if timezone != "" {
		if loc, err := time.LoadLocation(timezone); err == nil {
			t = t.In(loc)
		}
		prop.Params.Set(ical.ParamTimezoneID, timezone)
		prop.Value = t.Format(icalDateTimeLayout)
	} else {
		prop.Value = t.UTC().Format(icalDateTimeUTCLayout)
	}
	return prop
}

func setEventDateProp(comp *ical.Component, propName string, t time.Time, allDay bool, timezone string) {
	comp.Props.Set(buildEventDateProp(propName, t, allDay, timezone))
}

func setUTCStampProp(comp *ical.Component, propName string, t time.Time) {
	prop := ical.NewProp(propName)
	prop.Value = t.UTC().Format(icalDateTimeUTCLayout)
	comp.Props.Set(prop)
}

func setSequenceProp(comp *ical.Component, seq int) {
	prop := ical.NewProp(ical.PropSequence)
	prop.Value = strconv.Itoa(seq)
	comp.Props.Set(prop)
}

func setRawProp(comp *ical.Component, propName, value string) {
	prop := ical.NewProp(propName)
	prop.Value = value
	comp.Props.Set(prop)
}

func buildAttendeeProp(raw string) *ical.Prop {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	var cn, email string
	if addr, err := mail.ParseAddress(raw); err == nil && addr.Address != "" {
		cn = strings.TrimSpace(addr.Name)
		email = strings.TrimSpace(addr.Address)
	} else {
		email = stripMailto(raw)
	}
	if email == "" {
		return nil
	}

	prop := ical.NewProp(ical.PropAttendee)
	prop.Value = "mailto:" + email
	if cn != "" {
		prop.Params.Set(ical.ParamCommonName, cn)
	}
	prop.Params.Set(ical.ParamRole, "REQ-PARTICIPANT")
	prop.Params.Set(ical.ParamParticipationStatus, "NEEDS-ACTION")
	return prop
}

func buildDisplayAlarm(minutes int) *ical.Component {
	alarm := ical.NewComponent(ical.CompAlarm)
	alarm.Props.SetText(ical.PropAction, "DISPLAY")
	alarm.Props.SetText(ical.PropDescription, "Reminder")
	trigger := ical.NewProp(ical.PropTrigger)
	if minutes == 0 {
		trigger.Value = "PT0S"
	} else {
		trigger.Value = fmt.Sprintf("-PT%dM", minutes)
	}
	alarm.Props.Set(trigger)
	return alarm
}

func normalizeAndValidateRRule(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToUpper(cleaned), "RRULE:") {
		cleaned = strings.TrimSpace(cleaned[len("RRULE:"):])
	}
	if cleaned == "" {
		return "", fmt.Errorf("empty RRULE")
	}
	if _, err := rrule.StrToROption(cleaned); err != nil {
		return "", fmt.Errorf("invalid RRULE %q: %w", raw, err)
	}
	return cleaned, nil
}

func propTextValue(comp *ical.Component, name string) string {
	prop := comp.Props.Get(name)
	if prop == nil {
		return ""
	}
	if txt, err := prop.Text(); err == nil {
		return txt
	}
	return prop.Value
}

func propRawValue(comp *ical.Component, name string) string {
	prop := comp.Props.Get(name)
	if prop == nil {
		return ""
	}
	return strings.TrimSpace(prop.Value)
}

func extractOrganizer(comp *ical.Component) string {
	prop := comp.Props.Get(ical.PropOrganizer)
	if prop == nil {
		return ""
	}
	email := stripMailto(prop.Value)
	cn := strings.TrimSpace(prop.Params.Get(ical.ParamCommonName))
	if cn != "" && email != "" && !strings.EqualFold(cn, email) {
		return fmt.Sprintf("%s <%s>", cn, email)
	}
	if email != "" {
		return email
	}
	return cn
}

func extractAttendees(comp *ical.Component) []Attendee {
	props := comp.Props.Values(ical.PropAttendee)
	if len(props) == 0 {
		return nil
	}
	out := make([]Attendee, 0, len(props))
	for _, p := range props {
		email := stripMailto(p.Value)
		if email == "" {
			continue
		}
		out = append(out, Attendee{
			Email:  email,
			Name:   strings.TrimSpace(p.Params.Get(ical.ParamCommonName)),
			Status: strings.TrimSpace(p.Params.Get(ical.ParamParticipationStatus)),
			Role:   strings.TrimSpace(p.Params.Get(ical.ParamRole)),
		})
	}
	return out
}

func extractAlarms(comp *ical.Component) []string {
	var alarms []string
	for _, child := range comp.Children {
		if child.Name != ical.CompAlarm {
			continue
		}
		trig := propRawValue(child, ical.PropTrigger)
		if trig != "" {
			alarms = append(alarms, trig)
		}
	}
	return alarms
}

func stripMailto(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 7 && strings.EqualFold(v[:7], "mailto:") {
		return strings.TrimSpace(v[7:])
	}
	return v
}

func joinCalendarPath(calendarPath, filename string) string {
	calPath := strings.TrimRight(strings.TrimSpace(calendarPath), "/")
	if calPath == "" {
		return "/" + strings.TrimLeft(filename, "/")
	}
	return calPath + "/" + strings.TrimLeft(filename, "/")
}

func parentCalendarPath(eventPath string) string {
	dir := path.Dir(strings.TrimSpace(eventPath))
	if dir == "." || dir == "/" {
		return "/"
	}
	return dir + "/"
}
