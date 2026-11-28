package calendar

import (
	"fmt"
	"net/mail"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
	"github.com/teambition/rrule-go"
)

const (
	icalDateLayout        = "20060102"
	icalDateTimeLayout    = "20060102T150405"
	icalDateTimeUTCLayout = "20060102T150405Z"
	defaultProdID         = "-//icloud-mcp//EN"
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
	UID          string `json:"uid"`
	Summary      string `json:"summary"`
	Start        string `json:"start"`
	End          string `json:"end"`
	AllDay       bool   `json:"all_day"`
	Location     string `json:"location,omitempty"`
	Status       string `json:"status,omitempty"`
	RRule        string `json:"rrule,omitempty"`
	IsRecurring  bool   `json:"is_recurring"`
}

// EventDetail is the complete representation of a calendar event.
type EventDetail struct {
	EventPath    string     `json:"event_path"`
	CalendarPath string     `json:"calendar_path"`
	UID          string     `json:"uid"`
	Summary      string     `json:"summary"`
	Start        string     `json:"start"`
	End          string     `json:"end"`
	AllDay       bool       `json:"all_day"`
	Timezone     string     `json:"timezone,omitempty"`
	Location     string     `json:"location,omitempty"`
	Description  string     `json:"description,omitempty"`
	URL          string     `json:"url,omitempty"`
	Status       string     `json:"status,omitempty"`
	Organizer    string     `json:"organizer,omitempty"`
	Attendees    []Attendee `json:"attendees,omitempty"`
	RRule        string     `json:"rrule,omitempty"`
	IsRecurring  bool       `json:"is_recurring"`
	Alarms       []string   `json:"alarms,omitempty"`
	Sequence     int        `json:"sequence"`
	ETag         string     `json:"etag,omitempty"`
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

func calendarToDetail(cal *ical.Calendar, eventPath, calendarPath, etag string) (*EventDetail, error) {
	comp := findMasterEventComponent(cal)
	if comp == nil {
		return nil, fmt.Errorf("calendar object %q contains no VEVENT component", eventPath)
	}
	return componentToDetail(comp, eventPath, calendarPath, etag)
}

func componentToDetail(comp *ical.Component, eventPath, calendarPath, etag string) (*EventDetail, error) {
	start, end, allDay, tz, err := extractEventBounds(comp)
	if err != nil {
		return nil, err
	}

	rawRRule := propRawValue(comp, ical.PropRecurrenceRule)
	seq := 0
	if seqProp := comp.Props.Get(ical.PropSequence); seqProp != nil {
		if n, parseErr := strconv.Atoi(strings.TrimSpace(seqProp.Value)); parseErr == nil {
			seq = n
		}
	}

	detail := &EventDetail{
		EventPath:    eventPath,
		CalendarPath: calendarPath,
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

func componentToSummary(comp *ical.Component, eventPath, calendarPath string, start, end time.Time, allDay bool, rruleStr string, isRecurring bool) EventSummary {
	return EventSummary{
		EventPath:    eventPath,
		CalendarPath: calendarPath,
		UID:          propTextValue(comp, ical.PropUID),
		Summary:      propTextValue(comp, ical.PropSummary),
		Start:        formatEventTime(start, allDay),
		End:          formatEventTime(end, allDay),
		AllDay:       allDay,
		Location:     propTextValue(comp, ical.PropLocation),
		Status:       propTextValue(comp, ical.PropStatus),
		RRule:        rruleStr,
		IsRecurring:  isRecurring,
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
	if req.ReminderMinutes != nil && *req.ReminderMinutes >= 0 {
		event.Children = append(event.Children, buildDisplayAlarm(*req.ReminderMinutes))
	}

	cal.Children = append(cal.Children, event.Component)
	return cal, nil
}

// patchCalendarEvent mutates only the explicitly provided fields of the master VEVENT
// in cal while preserving all untouched properties (e.g. X-APPLE-STRUCTURED-LOCATION,
// unknown X-* properties, UID, ORGANIZER, etc.), incrementing SEQUENCE, and updating
// DTSTAMP and LAST-MODIFIED.
func patchCalendarEvent(cal *ical.Calendar, req UpdateEventRequest, now time.Time) error {
	comp := findMasterEventComponent(cal)
	if comp == nil {
		return fmt.Errorf("calendar object %q contains no VEVENT component", req.EventPath)
	}

	if req.Summary != nil {
		comp.Props.SetText(ical.PropSummary, *req.Summary)
	}
	if req.Location != nil {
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
		} else if req.Start != nil && existingDur > 0 && !targetAllDay {
			newEnd = newStart.Add(existingDur)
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

	if req.ReminderMinutes != nil {
		kept := make([]*ical.Component, 0, len(comp.Children)+1)
		for _, child := range comp.Children {
			if child.Name != ical.CompAlarm {
				kept = append(kept, child)
			}
		}
		if *req.ReminderMinutes >= 0 {
			kept = append(kept, buildDisplayAlarm(*req.ReminderMinutes))
		}
		comp.Children = kept
	}

	nextSeq := 1
	if seqProp := comp.Props.Get(ical.PropSequence); seqProp != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(seqProp.Value)); err == nil && n >= 0 {
			nextSeq = n + 1
		}
	}
	setSequenceProp(comp, nextSeq)
	setUTCStampProp(comp, ical.PropDateTimeStamp, now)
	setUTCStampProp(comp, ical.PropLastModified, now)

	return nil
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

func setEventDateProp(comp *ical.Component, propName string, t time.Time, allDay bool, timezone string) {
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
	comp.Props.Set(prop)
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
