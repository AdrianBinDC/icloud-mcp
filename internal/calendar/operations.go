package calendar

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"
	"github.com/google/uuid"
)

const (
	defaultListEventsLimit = 200
	maxListEventsLimit     = 500
	maxCalendarConcurrency = 4
)

// ListEventsRequest configures calendar event listing and recurrence expansion.
type ListEventsRequest struct {
	CalendarPath string
	Start        string // RFC3339 or YYYY-MM-DD (defaults to now)
	End          string // RFC3339 or YYYY-MM-DD (date-only is inclusive of that day; defaults to Start + 7d)
	Timezone     string // Optional IANA timezone for interpreting date-only Start/End (defaults to UTC)
	Query        string // Optional case-insensitive substring filter across summary/description/location/attendees
	Limit        int    // Maximum event occurrences to return (default 200, max 500)
}

// CalendarWarning captures a non-fatal per-calendar failure during multi-calendar queries.
type CalendarWarning struct {
	CalendarPath string `json:"calendar_path"`
	CalendarName string `json:"calendar_name,omitempty"`
	Error        string `json:"error"`
}

// ListEventsResult is the structured result returned by ListEvents.
type ListEventsResult struct {
	Events       []EventSummary    `json:"events"`
	Count        int               `json:"count"`
	TotalMatched int               `json:"total_matched"`
	HasMore      bool              `json:"has_more"`
	Warnings     []CalendarWarning `json:"warnings,omitempty"`
}

// GetEventRequest identifies a calendar event by direct EventPath or by CalendarPath + UID.
type GetEventRequest struct {
	EventPath    string
	CalendarPath string
	UID          string
}

// CreateEventRequest holds fields for creating a new VEVENT.
type CreateEventRequest struct {
	CalendarPath        string
	Summary             string
	Start               string
	End                 string
	AllDay              bool
	Timezone            string
	Location            string
	Description         string
	URL                 string
	Status              string
	Transparency        string
	Attendees           []string
	RRule               string
	ReminderMinutes     *int
	ReminderMinutesList []int
}

// UpdateEventRequest holds partial patch fields for non-destructively updating a VEVENT.
// For slice fields (Attendees, ReminderMinutesList): nil leaves existing values unchanged;
// non-nil empty slice clears them.
type UpdateEventRequest struct {
	EventPath           string
	RecurrenceID        string // Optional: patch only this single occurrence via RECURRENCE-ID override
	ETag                string // Optional optimistic-concurrency precondition
	Summary             *string
	Start               *string
	End                 *string
	AllDay              *bool
	Timezone            *string
	Location            *string
	Description         *string
	URL                 *string
	Status              *string
	Transparency        *string
	Attendees           []string
	RRule               *string
	ReminderMinutes     *int
	ReminderMinutesList []int
}

// DeleteEventRequest configures deleting a whole event/series or excluding a single recurring occurrence.
type DeleteEventRequest struct {
	EventPath    string
	CalendarPath string
	UID          string
	RecurrenceID string // Optional: cancel only this single occurrence via EXDATE
	DeleteSeries bool   // Required when deleting an entire recurring series
	DryRun       bool   // Inspect target without modifying or deleting (allowed in read-only mode)
	ETag         string // Optional optimistic-concurrency precondition
}

// DeleteEventResult summarizes the outcome (or dry-run preview) of DeleteEvent.
type DeleteEventResult struct {
	Deleted      bool   `json:"deleted"`
	DryRun       bool   `json:"dry_run,omitempty"`
	Action       string `json:"action"` // "delete_event" | "delete_series" | "exclude_instance"
	EventPath    string `json:"event_path"`
	CalendarPath string `json:"calendar_path,omitempty"`
	UID          string `json:"uid,omitempty"`
	Summary      string `json:"summary,omitempty"`
	IsRecurring  bool   `json:"is_recurring"`
	RecurrenceID string `json:"recurrence_id,omitempty"`
	ETag         string `json:"etag,omitempty"`
}

// MoveEventRequest configures moving an event .ics object to another calendar.
type MoveEventRequest struct {
	EventPath               string
	DestinationCalendarPath string
	DryRun                  bool
	ETag                    string
}

// MoveEventResult summarizes a cross-calendar event move (or dry-run preview).
type MoveEventResult struct {
	Moved                   bool         `json:"moved"`
	DryRun                  bool         `json:"dry_run,omitempty"`
	Method                  string       `json:"method,omitempty"` // "move" | "copy_delete" | "copy_new_uid_delete" | "dry_run"
	UIDReassigned           bool         `json:"uid_reassigned,omitempty"`
	SourceEventPath         string       `json:"source_event_path"`
	DestinationEventPath    string       `json:"destination_event_path"`
	DestinationCalendarPath string       `json:"destination_calendar_path"`
	Event                   *EventDetail `json:"event"`
}

// DeleteCalendarRequest configures deleting an entire CalDAV calendar collection.
type DeleteCalendarRequest struct {
	CalendarPath        string
	ConfirmCalendarName string // Required when DryRun=false: must match the calendar's display name (case-insensitive)
	DryRun              bool   // Preview calendar metadata without deleting (allowed in read-only mode)
}

// DeleteCalendarResult summarizes the outcome (or dry-run preview) of DeleteCalendar.
type DeleteCalendarResult struct {
	Deleted      bool   `json:"deleted"`
	DryRun       bool   `json:"dry_run,omitempty"`
	CalendarPath string `json:"calendar_path"`
	CalendarName string `json:"calendar_name"`
	ReadOnly     bool   `json:"read_only"`
}

// RespondEventRequest configures an RSVP (PARTSTAT update) to a calendar invitation.
type RespondEventRequest struct {
	EventPath     string
	Response      string // "accepted" | "declined" | "tentative"
	RecurrenceID  string // Optional: RSVP to a single occurrence of a recurring invite
	AttendeeEmail string // Optional: override attendee email to match (defaults to configured iCloud emails)
	ETag          string
}

// RespondEventResult summarizes the outcome of RespondEvent.
type RespondEventResult struct {
	Updated       bool         `json:"updated"`
	AttendeeEmail string       `json:"attendee_email"`
	Response      string       `json:"response"`
	PartStat      string       `json:"partstat"`
	RecurrenceID  string       `json:"recurrence_id,omitempty"`
	Event         *EventDetail `json:"event"`
}

// ListCalendars returns all VEVENT-capable calendars, excluding iCloud scheduling
// collections (/inbox/, /outbox/, /notification/) and VTODO-only reminder lists.
func (s *Service) ListCalendars(ctx context.Context) ([]Calendar, error) {
	var rawCalendars []caldav.Calendar
	err := s.doWithSessionRetry404(ctx, func(rctx context.Context, sess session) error {
		cals, findErr := sess.client.FindCalendars(rctx, sess.homeSetPath)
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
// returns results sorted by Start ascending along with truncation and partial-failure metadata.
func (s *Service) ListEvents(ctx context.Context, req ListEventsRequest) (*ListEventsResult, error) {
	windowStart, windowEnd, err := resolveListWindow(req.Start, req.End, req.Timezone)
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultListEventsLimit
	} else if limit > maxListEventsLimit {
		limit = maxListEventsLimit
	}

	type calTarget struct {
		path string
		name string
	}

	var targets []calTarget
	explicitCalendar := strings.TrimSpace(req.CalendarPath) != ""
	if explicitCalendar {
		targets = []calTarget{{path: strings.TrimSpace(req.CalendarPath)}}
	} else {
		cals, listErr := s.ListCalendars(ctx)
		if listErr != nil {
			return nil, listErr
		}
		targets = make([]calTarget, 0, len(cals))
		for _, c := range cals {
			targets = append(targets, calTarget{path: c.Path, name: c.Name})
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

	type queryOutcome struct {
		target calTarget
		events []expandedEvent
		err    error
	}

	outcomes := make([]queryOutcome, len(targets))
	if len(targets) == 1 {
		events, qErr := s.querySingleCalendar(ctx, targets[0].path, targets[0].name, calQuery, windowStart, windowEnd, needle)
		outcomes[0] = queryOutcome{target: targets[0], events: events, err: qErr}
	} else if len(targets) > 1 {
		sem := make(chan struct{}, maxCalendarConcurrency)
		var wg sync.WaitGroup
		for i, target := range targets {
			wg.Add(1)
			go func(idx int, t calTarget) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				events, qErr := s.querySingleCalendar(ctx, t.path, t.name, calQuery, windowStart, windowEnd, needle)
				outcomes[idx] = queryOutcome{target: t, events: events, err: qErr}
			}(i, target)
		}
		wg.Wait()
	}

	var expanded []expandedEvent
	var warnings []CalendarWarning
	var succeeded int
	var firstErr error

	for _, out := range outcomes {
		if out.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("query calendar %q: %w", out.target.path, out.err)
			}
			warnings = append(warnings, CalendarWarning{
				CalendarPath: out.target.path,
				CalendarName: out.target.name,
				Error:        out.err.Error(),
			})
			continue
		}
		succeeded++
		expanded = append(expanded, out.events...)
	}

	if explicitCalendar && firstErr != nil {
		return nil, firstErr
	}
	if len(targets) > 0 && succeeded == 0 && firstErr != nil {
		return nil, firstErr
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

	totalMatched := len(expanded)
	hasMore := false
	if len(expanded) > limit {
		expanded = expanded[:limit]
		hasMore = true
	}

	summaries := make([]EventSummary, 0, len(expanded))
	for _, item := range expanded {
		summaries = append(summaries, item.summary)
	}
	return &ListEventsResult{
		Events:       summaries,
		Count:        len(summaries),
		TotalMatched: totalMatched,
		HasMore:      hasMore,
		Warnings:     warnings,
	}, nil
}

func (s *Service) querySingleCalendar(
	ctx context.Context,
	calPath, calName string,
	calQuery *caldav.CalendarQuery,
	windowStart, windowEnd time.Time,
	needle string,
) ([]expandedEvent, error) {
	var objs []caldav.CalendarObject
	err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		res, qErr := sess.client.QueryCalendar(rctx, calPath, calQuery)
		if qErr != nil {
			return qErr
		}
		objs = res
		return nil
	})
	if err != nil {
		return nil, err
	}

	var matched []expandedEvent
	for _, obj := range objs {
		instances := expandCalendarObject(obj, calPath, calName, windowStart, windowEnd)
		for _, inst := range instances {
			if needle != "" && !strings.Contains(inst.searchText, needle) {
				continue
			}
			matched = append(matched, inst)
		}
	}
	return matched, nil
}

// GetEvent retrieves full details for an event identified by EventPath directly or by CalendarPath + UID.
func (s *Service) GetEvent(ctx context.Context, req GetEventRequest) (*EventDetail, error) {
	eventPath := strings.TrimSpace(req.EventPath)
	calPath := strings.TrimSpace(req.CalendarPath)
	uid := strings.TrimSpace(req.UID)

	if eventPath != "" {
		var obj *caldav.CalendarObject
		err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
			res, getErr := s.getCalendarObjectWithRetry(rctx, sess, eventPath)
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
		return calendarToDetail(obj.Data, resolvedPath, resolvedCalPath, "", obj.ETag)
	}

	if uid == "" {
		return nil, fmt.Errorf("either event_path or uid is required")
	}

	obj, resolvedCalPath, resolvedCalName, err := s.findEventByUID(ctx, calPath, uid)
	if err != nil {
		return nil, err
	}
	return calendarToDetail(obj.Data, obj.Path, resolvedCalPath, resolvedCalName, obj.ETag)
}

func (s *Service) findEventByUID(ctx context.Context, calPath, uid string) (*caldav.CalendarObject, string, string, error) {
	type calTarget struct {
		path string
		name string
	}

	var searchTargets []calTarget
	if calPath != "" {
		searchTargets = []calTarget{{path: calPath}}
	} else {
		cals, listErr := s.ListCalendars(ctx)
		if listErr != nil {
			return nil, "", "", listErr
		}
		for _, c := range cals {
			searchTargets = append(searchTargets, calTarget{path: c.Path, name: c.Name})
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

	for _, target := range searchTargets {
		var objs []caldav.CalendarObject
		err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
			res, qErr := sess.client.QueryCalendar(rctx, target.path, uidQuery)
			if qErr != nil {
				return qErr
			}
			objs = res
			return nil
		})
		if err != nil {
			return nil, "", "", fmt.Errorf("query event UID %q in %q: %w", uid, target.path, err)
		}
		for i := range objs {
			comp := findMasterEventComponent(objs[i].Data)
			if comp == nil {
				continue
			}
			if propTextValue(comp, ical.PropUID) == uid {
				obj := objs[i]
				return &obj, target.path, target.name, nil
			}
		}
	}

	return nil, "", "", fmt.Errorf("calendar event with UID %q not found", uid)
}

// CreateEvent creates a new VEVENT at <CalendarPath>/<uid>.ics via PutCalendarObject
// with If-None-Match: * so an existing resource is never silently overwritten.
// If CalendarPath is omitted, the default writable calendar is selected automatically.
func (s *Service) CreateEvent(ctx context.Context, req CreateEventRequest) (*EventDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if strings.TrimSpace(req.Summary) == "" {
		return nil, fmt.Errorf("summary is required")
	}
	if strings.TrimSpace(req.Start) == "" || strings.TrimSpace(req.End) == "" {
		return nil, fmt.Errorf("start and end are required")
	}

	calPath := strings.TrimSpace(req.CalendarPath)
	calName := ""
	if calPath == "" {
		resolvedPath, resolvedName, err := s.resolveDefaultCalendar(ctx)
		if err != nil {
			return nil, err
		}
		calPath = resolvedPath
		calName = resolvedName
	}

	uid := uuid.NewString()
	cal, err := buildNewCalendarEvent(req, uid, time.Now().UTC())
	if err != nil {
		return nil, err
	}

	eventPath := joinCalendarPath(calPath, uid+".ics")
	var putObj *caldav.CalendarObject
	err = s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		res, putErr := sess.client.PutCalendarObject(rctx, eventPath, cal, &caldav.PutCalendarObjectOptions{
			IfNoneMatch: webdav.ConditionalMatch("*"),
		})
		if putErr != nil {
			if isPreconditionFailed(putErr) {
				return fmt.Errorf("%w: %v", ErrConflict, putErr)
			}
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
	return calendarToDetail(cal, eventPath, calPath, calName, etag)
}

func (s *Service) resolveDefaultCalendar(ctx context.Context) (string, string, error) {
	cals, err := s.ListCalendars(ctx)
	if err != nil {
		return "", "", fmt.Errorf("resolve default calendar: %w", err)
	}
	var writable []Calendar
	for _, c := range cals {
		if !c.ReadOnly {
			writable = append(writable, c)
		}
	}
	if len(writable) == 0 {
		return "", "", fmt.Errorf("no writable iCloud event calendars found")
	}
	for _, preferred := range []string{"home", "calendar", "personal"} {
		for _, c := range writable {
			if strings.EqualFold(strings.TrimSpace(c.Name), preferred) {
				return c.Path, c.Name, nil
			}
		}
	}
	return writable[0].Path, writable[0].Name, nil
}

// UpdateEvent fetches the existing .ics object, validates optional ETag, applies a
// non-destructive patch (either to the master series or to a single recurrence_id
// override VEVENT), and writes it back via PutCalendarObject with If-Match locking.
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
	err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		existing, getErr := s.getCalendarObjectWithRetry(rctx, sess, eventPath)
		if getErr != nil {
			return fmt.Errorf("fetch existing event %q: %w", eventPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return fmt.Errorf("%w: expected %q, server has %q", ErrConflict, req.ETag, existing.ETag)
		}

		now := time.Now().UTC()
		if strings.TrimSpace(req.RecurrenceID) != "" {
			if patchErr := patchEventInstance(existing.Data, req, now); patchErr != nil {
				return patchErr
			}
		} else {
			if patchErr := patchCalendarEvent(existing.Data, req, now); patchErr != nil {
				return patchErr
			}
		}

		var putOpts *caldav.PutCalendarObjectOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			putOpts = &caldav.PutCalendarObjectOptions{IfMatch: match}
		}
		putObj, putErr := sess.client.PutCalendarObject(rctx, eventPath, existing.Data, putOpts)
		if putErr != nil {
			if isPreconditionFailed(putErr) {
				return fmt.Errorf("%w: %v", ErrConflict, putErr)
			}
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

	return calendarToDetail(updatedCal, eventPath, parentCalendarPath(eventPath), "", updatedETag)
}

// DeleteEvent deletes a calendar event/series or cancels a single recurring occurrence
// via EXDATE. Supports dry_run (allowed in read-only mode), UID lookup, ETag locking,
// and guards against accidentally deleting an entire recurring series.
func (s *Service) DeleteEvent(ctx context.Context, req DeleteEventRequest) (*DeleteEventResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}

	eventPath := strings.TrimSpace(req.EventPath)
	calPath := strings.TrimSpace(req.CalendarPath)
	uid := strings.TrimSpace(req.UID)
	recID := strings.TrimSpace(req.RecurrenceID)

	if eventPath == "" {
		if uid == "" {
			return nil, fmt.Errorf("either event_path or uid is required")
		}
		obj, foundCalPath, _, err := s.findEventByUID(ctx, calPath, uid)
		if err != nil {
			return nil, err
		}
		eventPath = obj.Path
		if calPath == "" {
			calPath = foundCalPath
		}
	}
	if calPath == "" {
		calPath = parentCalendarPath(eventPath)
	}

	var result *DeleteEventResult
	err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		existing, getErr := s.getCalendarObjectWithRetry(rctx, sess, eventPath)
		if getErr != nil {
			return fmt.Errorf("fetch event %q for delete: %w", eventPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return fmt.Errorf("%w: expected %q, server has %q", ErrConflict, req.ETag, existing.ETag)
		}

		comp := findMasterEventComponent(existing.Data)
		summary := ""
		resolvedUID := uid
		if comp != nil {
			summary = propTextValue(comp, ical.PropSummary)
			if u := propTextValue(comp, ical.PropUID); u != "" {
				resolvedUID = u
			}
		}
		recurring := isRecurringCalendar(existing.Data)

		// Determine intended action and enforce recurring-series delete guard.
		action := "delete_event"
		if recurring {
			if recID != "" {
				action = "exclude_instance"
			} else {
				action = "delete_series"
			}
		}

		if req.DryRun {
			if !recurring && recID != "" {
				return fmt.Errorf("event %q is not recurring; omit recurrence_id to delete it", eventPath)
			}
			result = &DeleteEventResult{
				Deleted:      false,
				DryRun:       true,
				Action:       action,
				EventPath:    eventPath,
				CalendarPath: calPath,
				UID:          resolvedUID,
				Summary:      summary,
				IsRecurring:  recurring,
				RecurrenceID: recID,
				ETag:         existing.ETag,
			}
			return nil
		}

		if recurring && recID == "" && !req.DeleteSeries {
			return fmt.Errorf("refusing to delete recurring series %q (%q) without confirmation: pass recurrence_id to cancel a single occurrence, or set delete_series=true to delete the entire series", eventPath, summary)
		}

		if recID != "" {
			deleteWhole, resolvedRecID, exErr := excludeEventInstance(existing.Data, recID, time.Now().UTC())
			if exErr != nil {
				return exErr
			}
			if !deleteWhole {
				var putOpts *caldav.PutCalendarObjectOptions
				if match := conditionalMatchETag(existing.ETag); match.IsSet() {
					putOpts = &caldav.PutCalendarObjectOptions{IfMatch: match}
				}
				putObj, putErr := sess.client.PutCalendarObject(rctx, eventPath, existing.Data, putOpts)
				if putErr != nil {
					if isPreconditionFailed(putErr) {
						return fmt.Errorf("%w: %v", ErrConflict, putErr)
					}
					return fmt.Errorf("exclude occurrence %q on %q: %w", resolvedRecID, eventPath, putErr)
				}
				newETag := existing.ETag
				if putObj != nil && putObj.ETag != "" {
					newETag = putObj.ETag
				}
				result = &DeleteEventResult{
					Deleted:      true,
					Action:       "exclude_instance",
					EventPath:    eventPath,
					CalendarPath: calPath,
					UID:          resolvedUID,
					Summary:      summary,
					IsRecurring:  true,
					RecurrenceID: resolvedRecID,
					ETag:         newETag,
				}
				return nil
			}
			// Standalone override had no other VEVENTs left: fall through to DELETE .ics.
			recID = resolvedRecID
		}

		var rmOpts *webdav.RemoveAllOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			rmOpts = &webdav.RemoveAllOptions{IfMatch: match}
		}
		if rmErr := sess.client.RemoveAll(rctx, eventPath, rmOpts); rmErr != nil {
			if isPreconditionFailed(rmErr) {
				return fmt.Errorf("%w: %v", ErrConflict, rmErr)
			}
			return fmt.Errorf("delete calendar event %q: %w", eventPath, rmErr)
		}
		result = &DeleteEventResult{
			Deleted:      true,
			Action:       action,
			EventPath:    eventPath,
			CalendarPath: calPath,
			UID:          resolvedUID,
			Summary:      summary,
			IsRecurring:  recurring,
			RecurrenceID: recID,
			ETag:         existing.ETag,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// MoveEvent losslessly moves an event .ics object (including recurrence overrides,
// alarms, and Apple X-* properties) from its current calendar to DestinationCalendarPath.
// It first attempts an atomic WebDAV MOVE (preserving the original UID); if the server
// rejects MOVE, it falls back to copy-then-delete, automatically minting a fresh UID if
// the server enforces cross-calendar UID uniqueness (CALDAV:no-uid-conflict / HTTP 412).
func (s *Service) MoveEvent(ctx context.Context, req MoveEventRequest) (*MoveEventResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	srcPath := strings.TrimSpace(req.EventPath)
	if srcPath == "" {
		return nil, fmt.Errorf("event_path is required")
	}
	destCal := strings.TrimSpace(req.DestinationCalendarPath)
	if destCal == "" {
		return nil, fmt.Errorf("destination_calendar_path is required")
	}
	srcCal := parentCalendarPath(srcPath)
	if strings.TrimRight(srcCal, "/") == strings.TrimRight(destCal, "/") {
		return nil, fmt.Errorf("event is already in calendar %q", destCal)
	}

	var movedCal *ical.Calendar
	var destPath string
	var destETag string
	var moveMethod string
	var uidReassigned bool

	err := s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		existing, getErr := s.getCalendarObjectWithRetry(rctx, sess, srcPath)
		if getErr != nil {
			return fmt.Errorf("fetch event %q for move: %w", srcPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return fmt.Errorf("%w: expected %q, server has %q", ErrConflict, req.ETag, existing.ETag)
		}

		filename := path.Base(srcPath)
		if filename == "" || filename == "." || filename == "/" {
			filename = uuid.NewString() + ".ics"
		}
		candidatePath := joinCalendarPath(destCal, filename)

		if req.DryRun {
			movedCal = existing.Data
			destPath = candidatePath
			destETag = existing.ETag
			moveMethod = "dry_run"
			return nil
		}

		// Tier 1: Native atomic WebDAV MOVE (preserves exact UID without duplicate-UID conflict).
		httpx.ResetDAVError(rctx)
		moveStatus, moveErr := s.moveCalendarObject(rctx, sess, srcPath, candidatePath, existing.ETag)
		if moveErr == nil {
			movedCal = existing.Data
			destPath = candidatePath
			moveMethod = "move"
			if refreshed, refErr := s.getCalendarObjectWithRetry(rctx, sess, candidatePath); refErr == nil && refreshed != nil {
				if refreshed.Data != nil {
					movedCal = refreshed.Data
				}
				destETag = refreshed.ETag
			}
			return nil
		}

		// If MOVE returned 412 due to a mid-flight source ETag mismatch, surface ErrConflict
		// instead of silently falling back; otherwise log and fall back to safe copy-delete.
		if moveStatus == http.StatusPreconditionFailed && existing.ETag != "" {
			if checkObj, checkErr := sess.client.GetCalendarObject(rctx, srcPath); checkErr == nil && checkObj != nil && checkObj.ETag != "" && !etagsEqual(existing.ETag, checkObj.ETag) {
				return fmt.Errorf("%w: source modified during move (expected %q, server has %q)", ErrConflict, existing.ETag, checkObj.ETag)
			}
		}

		moveDetail, _ := httpx.LastDAVError(rctx)
		s.logWarn(rctx, "caldav MOVE failed; falling back to copy-delete",
			slog.Int("dav_status", moveStatus),
			slog.String("dav_conditions", strings.Join(moveDetail.XMLConditions, ",")),
			slog.String("dav_body", moveDetail.BodySnippet),
			slog.String("error", moveErr.Error()),
		)

		// Tier 2: Copy to destination (PUT), then DELETE source only after destination write succeeds.
		httpx.ResetDAVError(rctx)
		putCal := existing.Data
		putMethod := "copy_delete"
		reassigned := false

		putObj, putErr := sess.client.PutCalendarObject(rctx, candidatePath, putCal, &caldav.PutCalendarObjectOptions{
			IfNoneMatch: webdav.ConditionalMatch("*"),
		})
		if putErr != nil && isPreconditionFailed(putErr) {
			// iCloud CalDAV returns 412 (CALDAV:no-uid-conflict) when the same UID already
			// exists in another calendar within the same home-set, or on filename collision.
			putDetail, _ := httpx.LastDAVError(rctx)
			s.logWarn(rctx, "caldav move destination PUT returned 412; retrying with fresh UID",
				slog.String("dav_conditions", strings.Join(putDetail.XMLConditions, ",")),
				slog.String("dav_body", putDetail.BodySnippet),
			)

			cloned := &ical.Calendar{Component: cloneComponent(existing.Data.Component)}
			newUID := uuid.NewString()
			reassignCalendarUID(cloned, newUID)
			candidatePath = joinCalendarPath(destCal, newUID+".ics")
			httpx.ResetDAVError(rctx)
			putObj, putErr = sess.client.PutCalendarObject(rctx, candidatePath, cloned, &caldav.PutCalendarObjectOptions{
				IfNoneMatch: webdav.ConditionalMatch("*"),
			})
			if putErr == nil {
				putCal = cloned
				putMethod = "copy_new_uid_delete"
				reassigned = true
			}
		}
		if putErr != nil {
			return fmt.Errorf("write event to destination %q: %w", candidatePath, httpx.FormatDAVError(rctx, putErr))
		}

		var rmOpts *webdav.RemoveAllOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			rmOpts = &webdav.RemoveAllOptions{IfMatch: match}
		}
		if rmErr := sess.client.RemoveAll(rctx, srcPath, rmOpts); rmErr != nil {
			if isPreconditionFailed(rmErr) {
				// Source was modified concurrently during copy; best-effort cleanup of destination copy.
				_ = sess.client.RemoveAll(rctx, candidatePath, nil)
				return fmt.Errorf("%w: %v", ErrConflict, rmErr)
			}
			return fmt.Errorf("copied event to %q but failed to remove source %q: %w", candidatePath, srcPath, httpx.FormatDAVError(rctx, rmErr))
		}

		movedCal = putCal
		destPath = candidatePath
		moveMethod = putMethod
		uidReassigned = reassigned
		if putObj != nil {
			destETag = putObj.ETag
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	detail, err := calendarToDetail(movedCal, destPath, destCal, "", destETag)
	if err != nil {
		return nil, err
	}
	return &MoveEventResult{
		Moved:                   !req.DryRun,
		DryRun:                  req.DryRun,
		Method:                  moveMethod,
		UIDReassigned:           uidReassigned,
		SourceEventPath:         srcPath,
		DestinationEventPath:    destPath,
		DestinationCalendarPath: destCal,
		Event:                   detail,
	}, nil
}

// DeleteCalendar deletes an entire CalDAV calendar collection after safety checks.
// Requires ConfirmCalendarName matching the calendar's display name (case-insensitive)
// when DryRun=false, blocks read-only calendars, and refuses to delete the last writable calendar.
func (s *Service) DeleteCalendar(ctx context.Context, req DeleteCalendarRequest) (*DeleteCalendarResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	targetPath := strings.TrimSpace(req.CalendarPath)
	if targetPath == "" {
		return nil, fmt.Errorf("calendar_path is required")
	}

	cals, err := s.ListCalendars(ctx)
	if err != nil {
		return nil, fmt.Errorf("lookup calendar %q: %w", targetPath, err)
	}

	normTarget := strings.TrimRight(targetPath, "/")
	var matched *Calendar
	writableCount := 0
	for i := range cals {
		if !cals[i].ReadOnly {
			writableCount++
		}
		if strings.TrimRight(strings.TrimSpace(cals[i].Path), "/") == normTarget {
			c := cals[i]
			matched = &c
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("calendar %q not found among VEVENT calendars", targetPath)
	}

	if req.DryRun {
		return &DeleteCalendarResult{
			Deleted:      false,
			DryRun:       true,
			CalendarPath: matched.Path,
			CalendarName: matched.Name,
			ReadOnly:     matched.ReadOnly,
		}, nil
	}

	if matched.ReadOnly {
		return nil, fmt.Errorf("refusing to delete read-only calendar %q (%q)", matched.Name, matched.Path)
	}
	if writableCount <= 1 {
		return nil, fmt.Errorf("refusing to delete %q: it is the only writable event calendar on this account", matched.Name)
	}
	confirm := strings.TrimSpace(req.ConfirmCalendarName)
	if confirm == "" || !strings.EqualFold(confirm, strings.TrimSpace(matched.Name)) {
		return nil, fmt.Errorf("confirmation required: pass confirm_calendar_name=%q to permanently delete calendar %q and all its events", matched.Name, matched.Path)
	}

	err = s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		return sess.client.RemoveAll(rctx, matched.Path, nil)
	})
	if err != nil {
		return nil, fmt.Errorf("delete calendar %q (%q): %w", matched.Name, matched.Path, err)
	}
	return &DeleteCalendarResult{
		Deleted:      true,
		CalendarPath: matched.Path,
		CalendarName: matched.Name,
		ReadOnly:     matched.ReadOnly,
	}, nil
}

// getCalendarObjectWithRetry fetches a single .ics object and retries once after a short
// cancellable backoff if iCloud returns a transient HTTP 400 Bad Request on the first GET.
func (s *Service) getCalendarObjectWithRetry(ctx context.Context, sess session, eventPath string) (*caldav.CalendarObject, error) {
	obj, err := sess.client.GetCalendarObject(ctx, eventPath)
	if err == nil {
		return obj, nil
	}
	if !isBadRequest(err) || ctx.Err() != nil {
		return nil, err
	}

	detail, _ := httpx.LastDAVError(ctx)
	s.logWarn(ctx, "transient CalDAV 400 on event fetch; retrying once",
		slog.String("pod_host", sess.podHost),
		slog.Int("dav_status", detail.StatusCode),
		slog.String("dav_conditions", strings.Join(detail.XMLConditions, ",")),
		slog.String("dav_body", detail.BodySnippet),
		slog.String("error", err.Error()),
	)

	if s.retryBackoff > 0 {
		timer := time.NewTimer(s.retryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	httpx.ResetDAVError(ctx)
	retryObj, retryErr := sess.client.GetCalendarObject(ctx, eventPath)
	if retryErr != nil {
		retryDetail, _ := httpx.LastDAVError(ctx)
		s.logWarn(ctx, "CalDAV event fetch failed after transient-400 retry",
			slog.String("pod_host", sess.podHost),
			slog.Int("dav_status", retryDetail.StatusCode),
			slog.String("dav_conditions", strings.Join(retryDetail.XMLConditions, ",")),
			slog.String("dav_body", retryDetail.BodySnippet),
			slog.String("error", retryErr.Error()),
		)
		return nil, retryErr
	}
	return retryObj, nil
}

// RespondEvent updates the current user's ATTENDEE PARTSTAT (ACCEPTED, DECLINED, or
// TENTATIVE) on an event or a single recurring occurrence via CalDAV PUT with If-Match.
func (s *Service) RespondEvent(ctx context.Context, req RespondEventRequest) (*RespondEventResult, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	eventPath := strings.TrimSpace(req.EventPath)
	if eventPath == "" {
		return nil, fmt.Errorf("event_path is required")
	}
	canonicalResp, partstat, err := normalizePartStatResponse(req.Response)
	if err != nil {
		return nil, err
	}

	var candidateEmails []string
	if override := strings.TrimSpace(req.AttendeeEmail); override != "" {
		candidateEmails = []string{override}
	} else {
		if s.cfg.Email != "" {
			candidateEmails = append(candidateEmails, s.cfg.Email)
		}
		if s.cfg.FromEmail != "" && !strings.EqualFold(s.cfg.FromEmail, s.cfg.Email) {
			candidateEmails = append(candidateEmails, s.cfg.FromEmail)
		}
	}

	var updatedCal *ical.Calendar
	var updatedETag string
	var matchedEmail string
	var resolvedRecID string

	err = s.doWithSession(ctx, func(rctx context.Context, sess session) error {
		existing, getErr := s.getCalendarObjectWithRetry(rctx, sess, eventPath)
		if getErr != nil {
			return fmt.Errorf("fetch event %q for RSVP: %w", eventPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return fmt.Errorf("%w: expected %q, server has %q", ErrConflict, req.ETag, existing.ETag)
		}

		matched, recID, rsvpErr := updateAttendeePartStat(existing.Data, candidateEmails, partstat, req.RecurrenceID, time.Now().UTC())
		if rsvpErr != nil {
			return rsvpErr
		}

		var putOpts *caldav.PutCalendarObjectOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			putOpts = &caldav.PutCalendarObjectOptions{IfMatch: match}
		}
		putObj, putErr := sess.client.PutCalendarObject(rctx, eventPath, existing.Data, putOpts)
		if putErr != nil {
			if isPreconditionFailed(putErr) {
				return fmt.Errorf("%w: %v", ErrConflict, putErr)
			}
			return fmt.Errorf("save RSVP on %q: %w", eventPath, putErr)
		}

		updatedCal = existing.Data
		matchedEmail = matched
		resolvedRecID = recID
		if putObj != nil {
			updatedETag = putObj.ETag
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	detail, err := calendarToDetail(updatedCal, eventPath, parentCalendarPath(eventPath), "", updatedETag)
	if err != nil {
		return nil, err
	}
	return &RespondEventResult{
		Updated:       true,
		AttendeeEmail: matchedEmail,
		Response:      canonicalResp,
		PartStat:      partstat,
		RecurrenceID:  resolvedRecID,
		Event:         detail,
	}, nil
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

func isDateOnlyString(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func resolveListWindow(rawStart, rawEnd, timezone string) (time.Time, time.Time, error) {
	tz := strings.TrimSpace(timezone)
	loc := time.UTC
	if tz != "" {
		loaded, err := time.LoadLocation(tz)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid timezone %q: %w", tz, err)
		}
		loc = loaded
	}

	var start time.Time
	if strings.TrimSpace(rawStart) == "" {
		start = time.Now().In(loc)
	} else {
		parsed, _, err := parseInputTime(rawStart, false, tz)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid start %q: %w", rawStart, err)
		}
		start = parsed
	}

	var end time.Time
	if strings.TrimSpace(rawEnd) == "" {
		end = start.Add(7 * 24 * time.Hour)
	} else {
		parsed, _, err := parseInputTime(rawEnd, false, tz)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid end %q: %w", rawEnd, err)
		}
		if isDateOnlyString(rawEnd) {
			// Treat date-only end (YYYY-MM-DD) as inclusive of that entire calendar day.
			parsed = parsed.AddDate(0, 0, 1)
		}
		end = parsed
	}

	if !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("end (%s) must be after start (%s)", end.Format(time.RFC3339), start.Format(time.RFC3339))
	}
	return start, end, nil
}
