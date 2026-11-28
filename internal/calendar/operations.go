package calendar

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
	"github.com/google/uuid"
)

// ListEventsRequest configures calendar event listing and recurrence expansion.
type ListEventsRequest struct {
	CalendarPath string
	Start        string // RFC3339 or YYYY-MM-DD (defaults to now)
	End          string // RFC3339 or YYYY-MM-DD (defaults to Start + 7d)
	Query        string // Optional case-insensitive substring filter across summary/description/location/attendees
}

// GetEventRequest identifies a calendar event by direct EventPath or by CalendarPath + UID.
type GetEventRequest struct {
	EventPath    string
	CalendarPath string
	UID          string
}

// CreateEventRequest holds fields for creating a new VEVENT.
type CreateEventRequest struct {
	CalendarPath    string
	Summary         string
	Start           string
	End             string
	AllDay          bool
	Timezone        string
	Location        string
	Description     string
	URL             string
	Attendees       []string
	RRule           string
	ReminderMinutes *int
}

// UpdateEventRequest holds partial patch fields for non-destructively updating a VEVENT.
// For Attendees: nil leaves existing attendees unchanged; non-nil empty slice clears them.
type UpdateEventRequest struct {
	EventPath       string
	Summary         *string
	Start           *string
	End             *string
	AllDay          *bool
	Timezone        *string
	Location        *string
	Description     *string
	URL             *string
	Attendees       []string
	RRule           *string
	ReminderMinutes *int
}

// ListCalendars returns all VEVENT-capable calendars, excluding iCloud scheduling
// collections (/inbox/, /outbox/, /notification/) and VTODO-only reminder lists.
func (s *Service) ListCalendars(ctx context.Context) ([]Calendar, error) {
	var rawCalendars []caldav.Calendar
	err := s.doWithSession(ctx, func(sess session) error {
		cals, findErr := sess.client.FindCalendars(ctx, sess.homeSetPath)
		if findErr != nil {
			return findErr
		}
		rawCalendars = cals
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list CalDAV calendars: %w", err)
	}

	result := make([]Calendar, 0, len(rawCalendars))
	for _, c := range rawCalendars {
		if !isEventCalendar(c) {
			continue
		}
		result = append(result, mapCalDAVCalendar(c))
	}

	sort.Slice(result, func(i, j int) bool {
		if !strings.EqualFold(result[i].Name, result[j].Name) {
			return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
		}
		return result[i].Path < result[j].Path
	})

	return result, nil
}

// ListEvents queries events intersecting [Start, End] (defaulting to [now, now+7d]),
// expands RRULE recurrences, applies optional case-insensitive Query filtering, and
// returns results sorted by Start ascending.
func (s *Service) ListEvents(ctx context.Context, req ListEventsRequest) ([]EventSummary, error) {
	windowStart, windowEnd, err := resolveListWindow(req.Start, req.End)
	if err != nil {
		return nil, err
	}

	var calPaths []string
	if p := strings.TrimSpace(req.CalendarPath); p != "" {
		calPaths = []string{p}
	} else {
		cals, listErr := s.ListCalendars(ctx)
		if listErr != nil {
			return nil, listErr
		}
		calPaths = make([]string, 0, len(cals))
		for _, c := range cals {
			calPaths = append(calPaths, c.Path)
		}
	}

	calQuery := &caldav.CalendarQuery{
		CompFilter: caldav.CompFilter{
			Name: ical.CompCalendar,
			Comps: []caldav.CompFilter{
				{
					Name:  ical.CompEvent,
					Start: windowStart.UTC(),
					End:   windowEnd.UTC(),
				},
			},
		},
	}

	needle := strings.ToLower(strings.TrimSpace(req.Query))
	var expanded []expandedEvent

	for _, calPath := range calPaths {
		var objs []caldav.CalendarObject
		err := s.doWithSession(ctx, func(sess session) error {
			res, qErr := sess.client.QueryCalendar(ctx, calPath, calQuery)
			if qErr != nil {
				return qErr
			}
			objs = res
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("query calendar %q: %w", calPath, err)
		}

		for _, obj := range objs {
			instances := expandCalendarObject(obj, calPath, windowStart, windowEnd)
			for _, inst := range instances {
				if needle != "" && !strings.Contains(inst.searchText, needle) {
					continue
				}
				expanded = append(expanded, inst)
			}
		}
	}

	sort.Slice(expanded, func(i, j int) bool {
		if !expanded[i].sortTime.Equal(expanded[j].sortTime) {
			return expanded[i].sortTime.Before(expanded[j].sortTime)
		}
		if expanded[i].summary.UID != expanded[j].summary.UID {
			return expanded[i].summary.UID < expanded[j].summary.UID
		}
		return expanded[i].summary.EventPath < expanded[j].summary.EventPath
	})

	summaries := make([]EventSummary, 0, len(expanded))
	for _, item := range expanded {
		summaries = append(summaries, item.summary)
	}
	return summaries, nil
}

// GetEvent retrieves full details for an event identified by EventPath directly or by CalendarPath + UID.
func (s *Service) GetEvent(ctx context.Context, req GetEventRequest) (*EventDetail, error) {
	eventPath := strings.TrimSpace(req.EventPath)
	calPath := strings.TrimSpace(req.CalendarPath)
	uid := strings.TrimSpace(req.UID)

	if eventPath != "" {
		var obj *caldav.CalendarObject
		err := s.doWithSession(ctx, func(sess session) error {
			res, getErr := sess.client.GetCalendarObject(ctx, eventPath)
			if getErr != nil {
				return getErr
			}
			obj = res
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("get calendar event %q: %w", eventPath, err)
		}
		resolvedCalPath := calPath
		if resolvedCalPath == "" {
			resolvedCalPath = parentCalendarPath(eventPath)
		}
		resolvedPath := eventPath
		if obj.Path != "" {
			resolvedPath = obj.Path
		}
		return calendarToDetail(obj.Data, resolvedPath, resolvedCalPath, obj.ETag)
	}

	if uid == "" {
		return nil, fmt.Errorf("either event_path or uid is required")
	}

	var searchPaths []string
	if calPath != "" {
		searchPaths = []string{calPath}
	} else {
		cals, listErr := s.ListCalendars(ctx)
		if listErr != nil {
			return nil, listErr
		}
		for _, c := range cals {
			searchPaths = append(searchPaths, c.Path)
		}
	}

	uidQuery := &caldav.CalendarQuery{
		CompFilter: caldav.CompFilter{
			Name: ical.CompCalendar,
			Comps: []caldav.CompFilter{
				{
					Name: ical.CompEvent,
					Props: []caldav.PropFilter{
						{
							Name:      ical.PropUID,
							TextMatch: &caldav.TextMatch{Text: uid},
						},
					},
				},
			},
		},
	}

	for _, cPath := range searchPaths {
		var objs []caldav.CalendarObject
		err := s.doWithSession(ctx, func(sess session) error {
			res, qErr := sess.client.QueryCalendar(ctx, cPath, uidQuery)
			if qErr != nil {
				return qErr
			}
			objs = res
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("query event UID %q in %q: %w", uid, cPath, err)
		}
		for _, obj := range objs {
			comp := findMasterEventComponent(obj.Data)
			if comp == nil {
				continue
			}
			if propTextValue(comp, ical.PropUID) == uid {
				return calendarToDetail(obj.Data, obj.Path, cPath, obj.ETag)
			}
		}
	}

	return nil, fmt.Errorf("calendar event with UID %q not found", uid)
}

// CreateEvent creates a new VEVENT at <CalendarPath>/<uid>.ics via PutCalendarObject.
func (s *Service) CreateEvent(ctx context.Context, req CreateEventRequest) (*EventDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	calPath := strings.TrimSpace(req.CalendarPath)
	if calPath == "" {
		return nil, fmt.Errorf("calendar_path is required")
	}
	if strings.TrimSpace(req.Summary) == "" {
		return nil, fmt.Errorf("summary is required")
	}
	if strings.TrimSpace(req.Start) == "" || strings.TrimSpace(req.End) == "" {
		return nil, fmt.Errorf("start and end are required")
	}

	uid := uuid.NewString()
	cal, err := buildNewCalendarEvent(req, uid, time.Now().UTC())
	if err != nil {
		return nil, err
	}

	eventPath := joinCalendarPath(calPath, uid+".ics")
	var putObj *caldav.CalendarObject
	err = s.doWithSession(ctx, func(sess session) error {
		res, putErr := sess.client.PutCalendarObject(ctx, eventPath, cal, nil)
		if putErr != nil {
			return putErr
		}
		putObj = res
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("create calendar event at %q: %w", eventPath, err)
	}

	etag := ""
	if putObj != nil {
		etag = putObj.ETag
	}
	return calendarToDetail(cal, eventPath, calPath, etag)
}

// UpdateEvent fetches the existing .ics object, applies a non-destructive patch preserving
// untouched properties and incrementing SEQUENCE, and writes it back via PutCalendarObject.
func (s *Service) UpdateEvent(ctx context.Context, req UpdateEventRequest) (*EventDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	eventPath := strings.TrimSpace(req.EventPath)
	if eventPath == "" {
		return nil, fmt.Errorf("event_path is required")
	}

	var updatedCal *ical.Calendar
	var updatedETag string
	err := s.doWithSession(ctx, func(sess session) error {
		existing, getErr := sess.client.GetCalendarObject(ctx, eventPath)
		if getErr != nil {
			return fmt.Errorf("fetch existing event %q: %w", eventPath, getErr)
		}
		if patchErr := patchCalendarEvent(existing.Data, req, time.Now().UTC()); patchErr != nil {
			return patchErr
		}
		putObj, putErr := sess.client.PutCalendarObject(ctx, eventPath, existing.Data, nil)
		if putErr != nil {
			return fmt.Errorf("save updated event %q: %w", eventPath, putErr)
		}
		updatedCal = existing.Data
		if putObj != nil {
			updatedETag = putObj.ETag
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return calendarToDetail(updatedCal, eventPath, parentCalendarPath(eventPath), updatedETag)
}

// DeleteEvent removes a calendar event object at eventPath via WebDAV DELETE (RemoveAll).
func (s *Service) DeleteEvent(ctx context.Context, eventPath string) error {
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	eventPath = strings.TrimSpace(eventPath)
	if eventPath == "" {
		return fmt.Errorf("event_path is required")
	}

	err := s.doWithSession(ctx, func(sess session) error {
		return sess.client.RemoveAll(ctx, eventPath, nil)
	})
	if err != nil {
		return fmt.Errorf("delete calendar event %q: %w", eventPath, err)
	}
	return nil
}

func isEventCalendar(c caldav.Calendar) bool {
	trimmed := strings.ToLower(strings.TrimRight(strings.TrimSpace(c.Path), "/"))
	if strings.HasSuffix(trimmed, "/inbox") ||
		strings.HasSuffix(trimmed, "/outbox") ||
		strings.HasSuffix(trimmed, "/notification") {
		return false
	}

	if len(c.SupportedComponentSet) > 0 {
		supportsEvent := false
		for _, comp := range c.SupportedComponentSet {
			if strings.EqualFold(strings.TrimSpace(comp), ical.CompEvent) {
				supportsEvent = true
				break
			}
		}
		if !supportsEvent {
			return false
		}
	}

	return true
}

func resolveListWindow(rawStart, rawEnd string) (time.Time, time.Time, error) {
	var start time.Time
	if strings.TrimSpace(rawStart) == "" {
		start = time.Now().UTC()
	} else {
		parsed, _, err := parseInputTime(rawStart, false, "")
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid start %q: %w", rawStart, err)
		}
		start = parsed
	}

	var end time.Time
	if strings.TrimSpace(rawEnd) == "" {
		end = start.Add(7 * 24 * time.Hour)
	} else {
		parsed, _, err := parseInputTime(rawEnd, false, "")
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid end %q: %w", rawEnd, err)
		}
		end = parsed
	}

	if !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("end (%s) must be after start (%s)", end.Format(time.RFC3339), start.Format(time.RFC3339))
	}
	return start, end, nil
}
