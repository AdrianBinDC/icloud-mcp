package mcpserver

import (
	"context"
	"log/slog"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listCalendarsArgs struct{}

type listCalendarsResult struct {
	Calendars []calendar.Calendar `json:"calendars"`
}

type listEventsArgs struct {
	CalendarPath string `json:"calendar_path,omitempty" jsonschema:"Optional CalDAV calendar path; queries all event calendars if omitted"`
	Start        string `json:"start,omitempty" jsonschema:"Start of window (RFC3339 or YYYY-MM-DD; defaults to now)"`
	End          string `json:"end,omitempty" jsonschema:"End of window (RFC3339 or YYYY-MM-DD; date-only is inclusive of that day; defaults to start + 7 days)"`
	Timezone     string `json:"timezone,omitempty" jsonschema:"Optional IANA timezone for interpreting date-only start/end (defaults to UTC)"`
	Query        string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter across summary, description, location, and attendees"`
	Limit        int    `json:"limit,omitempty" jsonschema:"Maximum event occurrences to return (default 200, max 500)"`
}

type getEventArgs struct {
	EventPath    string `json:"event_path,omitempty" jsonschema:"Direct CalDAV resource path of the event (.ics)"`
	CalendarPath string `json:"calendar_path,omitempty" jsonschema:"Calendar path to search when looking up by uid"`
	UID          string `json:"uid,omitempty" jsonschema:"Event UID (used with calendar_path if event_path is omitted)"`
}

type createEventArgs struct {
	CalendarPath        string   `json:"calendar_path,omitempty" jsonschema:"Optional target CalDAV calendar path (from calendar_list_calendars); auto-selects default writable calendar if omitted"`
	Summary             string   `json:"summary" jsonschema:"Event title/summary"`
	Start               string   `json:"start" jsonschema:"Event start time (RFC3339, or YYYY-MM-DD when all_day=true)"`
	End                 string   `json:"end" jsonschema:"Event end time (RFC3339, or YYYY-MM-DD when all_day=true)"`
	AllDay              bool     `json:"all_day,omitempty" jsonschema:"Whether this is an all-day event"`
	Timezone            string   `json:"timezone,omitempty" jsonschema:"Optional IANA timezone (e.g. America/New_York)"`
	Location            string   `json:"location,omitempty" jsonschema:"Optional event location"`
	Description         string   `json:"description,omitempty" jsonschema:"Optional event description/notes"`
	URL                 string   `json:"url,omitempty" jsonschema:"Optional URL associated with the event"`
	Status              string   `json:"status,omitempty" jsonschema:"Optional event status: CONFIRMED, TENTATIVE, or CANCELLED"`
	Transparency        string   `json:"transparency,omitempty" jsonschema:"Optional free/busy transparency: OPAQUE (busy) or TRANSPARENT (free)"`
	Attendees           []string `json:"attendees,omitempty" jsonschema:"Optional list of attendee email addresses"`
	RRule               string   `json:"rrule,omitempty" jsonschema:"Optional RFC 5545 recurrence rule (e.g. FREQ=WEEKLY;BYDAY=MO,WE)"`
	ReminderMinutes     *int     `json:"reminder_minutes,omitempty" jsonschema:"Optional reminder alert minutes before start (e.g. 15; 0 triggers at start time)"`
	ReminderMinutesList []int    `json:"reminder_minutes_list,omitempty" jsonschema:"Optional list of reminder alert minutes before start (e.g. [15, 60]); takes precedence over reminder_minutes"`
}

type updateEventArgs struct {
	EventPath           string   `json:"event_path" jsonschema:"CalDAV resource path of the existing event to patch"`
	RecurrenceID        string   `json:"recurrence_id,omitempty" jsonschema:"Optional recurrence_id (RFC3339 or YYYY-MM-DD) to patch only a single occurrence via a RECURRENCE-ID override"`
	ETag                string   `json:"etag,omitempty" jsonschema:"Optional ETag for optimistic-concurrency precondition checking"`
	Summary             *string  `json:"summary,omitempty" jsonschema:"Updated event title/summary"`
	Start               *string  `json:"start,omitempty" jsonschema:"Updated start time (RFC3339 or YYYY-MM-DD)"`
	End                 *string  `json:"end,omitempty" jsonschema:"Updated end time (RFC3339 or YYYY-MM-DD)"`
	AllDay              *bool    `json:"all_day,omitempty" jsonschema:"Updated all-day flag"`
	Timezone            *string  `json:"timezone,omitempty" jsonschema:"Updated IANA timezone"`
	Location            *string  `json:"location,omitempty" jsonschema:"Updated location (empty string clears)"`
	Description         *string  `json:"description,omitempty" jsonschema:"Updated description (empty string clears)"`
	URL                 *string  `json:"url,omitempty" jsonschema:"Updated URL (empty string clears)"`
	Status              *string  `json:"status,omitempty" jsonschema:"Updated event status: CONFIRMED, TENTATIVE, or CANCELLED (empty string clears)"`
	Transparency        *string  `json:"transparency,omitempty" jsonschema:"Updated free/busy transparency: OPAQUE or TRANSPARENT (empty string clears)"`
	Attendees           []string `json:"attendees,omitempty" jsonschema:"Replacement attendee emails (omit to leave unchanged, empty array to clear)"`
	RRule               *string  `json:"rrule,omitempty" jsonschema:"Updated RRULE (empty string clears recurrence)"`
	ReminderMinutes     *int     `json:"reminder_minutes,omitempty" jsonschema:"Updated reminder minutes before start (0 triggers at start time, -1 clears all reminders)"`
	ReminderMinutesList []int    `json:"reminder_minutes_list,omitempty" jsonschema:"Replacement list of reminder minutes before start (omit to leave unchanged, empty array to clear)"`
}

type deleteEventArgs struct {
	EventPath    string `json:"event_path,omitempty" jsonschema:"Direct CalDAV resource path of the event (.ics); omit when identifying by uid"`
	CalendarPath string `json:"calendar_path,omitempty" jsonschema:"Optional calendar path to search when deleting by uid"`
	UID          string `json:"uid,omitempty" jsonschema:"Optional event UID to locate and delete when event_path is omitted"`
	RecurrenceID string `json:"recurrence_id,omitempty" jsonschema:"Optional recurrence_id (RFC3339 or YYYY-MM-DD) to cancel only a single occurrence via EXDATE"`
	DeleteSeries bool   `json:"delete_series,omitempty" jsonschema:"Required true to confirm deleting an entire recurring series"`
	DryRun       bool   `json:"dry_run,omitempty" jsonschema:"If true, inspect target and preview delete action without modifying or deleting (allowed in read-only mode)"`
	ETag         string `json:"etag,omitempty" jsonschema:"Optional ETag for optimistic-concurrency precondition checking"`
}

type moveEventArgs struct {
	EventPath               string `json:"event_path" jsonschema:"CalDAV resource path of the event (.ics) to move"`
	DestinationCalendarPath string `json:"destination_calendar_path" jsonschema:"Target CalDAV calendar path (from calendar_list_calendars)"`
	DryRun                  bool   `json:"dry_run,omitempty" jsonschema:"If true, preview the move target without modifying either calendar (allowed in read-only mode)"`
	ETag                    string `json:"etag,omitempty" jsonschema:"Optional ETag for optimistic-concurrency precondition checking"`
}

type deleteCalendarArgs struct {
	CalendarPath        string `json:"calendar_path" jsonschema:"CalDAV calendar collection path to delete (from calendar_list_calendars)"`
	ConfirmCalendarName string `json:"confirm_calendar_name,omitempty" jsonschema:"Required when dry_run=false: must exactly match the calendar's display name (case-insensitive) to prevent accidental deletion"`
	DryRun              bool   `json:"dry_run,omitempty" jsonschema:"Recommended true first: preview calendar metadata without deleting (allowed in read-only mode)"`
}

type respondEventArgs struct {
	EventPath     string `json:"event_path" jsonschema:"CalDAV resource path of the invitation event (.ics)"`
	Response      string `json:"response" jsonschema:"RSVP status: accepted, declined, or tentative"`
	RecurrenceID  string `json:"recurrence_id,omitempty" jsonschema:"Optional recurrence_id (RFC3339 or YYYY-MM-DD) to RSVP to a single occurrence of a recurring invite"`
	AttendeeEmail string `json:"attendee_email,omitempty" jsonschema:"Optional attendee email override to match (defaults to configured iCloud email addresses)"`
	ETag          string `json:"etag,omitempty" jsonschema:"Optional ETag for optimistic-concurrency precondition checking"`
}

func countUpdatedEventFields(args updateEventArgs) int {
	n := 0
	if args.Summary != nil {
		n++
	}
	if args.Start != nil {
		n++
	}
	if args.End != nil {
		n++
	}
	if args.AllDay != nil {
		n++
	}
	if args.Timezone != nil {
		n++
	}
	if args.Location != nil {
		n++
	}
	if args.Description != nil {
		n++
	}
	if args.URL != nil {
		n++
	}
	if args.Status != nil {
		n++
	}
	if args.Transparency != nil {
		n++
	}
	if args.Attendees != nil {
		n++
	}
	if args.RRule != nil {
		n++
	}
	if args.ReminderMinutes != nil {
		n++
	}
	if args.ReminderMinutesList != nil {
		n++
	}
	return n
}

func registerCalendarTools(srv *mcp.Server, deps Deps) {
	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_list_calendars",
		Description: "List all VEVENT-capable Apple iCloud Calendars (excludes scheduling inbox/outbox and legacy VTODO lists).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, func(ctx context.Context, _ listCalendarsArgs, meta *toolMeta) (listCalendarsResult, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		cals, err := deps.Calendar.ListCalendars(ctx)
		if err != nil {
			return listCalendarsResult{}, err
		}
		if cals == nil {
			cals = []calendar.Calendar{}
		}
		meta.Add(slog.Int("result_count", len(cals)))
		return listCalendarsResult{Calendars: cals}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_list_events",
		Description: "Query Apple iCloud Calendar events in a time window with RFC 5545 RRULE/EXDATE/RECURRENCE-ID recurrence expansion into concrete occurrences, optional timezone and limit, and partial-failure warnings.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, func(ctx context.Context, args listEventsArgs, meta *toolMeta) (*calendar.ListEventsResult, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		meta.Add(slog.Bool("all_calendars", args.CalendarPath == ""))
		meta.Add(slog.Bool("has_query", args.Query != ""))

		res, err := deps.Calendar.ListEvents(ctx, calendar.ListEventsRequest{
			CalendarPath: args.CalendarPath,
			Start:        args.Start,
			End:          args.End,
			Timezone:     args.Timezone,
			Query:        args.Query,
			Limit:        args.Limit,
		})
		if err != nil {
			return nil, err
		}
		if res.Events == nil {
			res.Events = []calendar.EventSummary{}
		}
		meta.Add(slog.Int("result_count", len(res.Events)))
		meta.Add(slog.Int("total_matched", res.TotalMatched))
		meta.Add(slog.Bool("has_more", res.HasMore))
		meta.Add(slog.Int("warning_count", len(res.Warnings)))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_get_event",
		Description: "Fetch full details of a single iCloud Calendar event by event_path or by calendar_path + uid.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, func(ctx context.Context, args getEventArgs, meta *toolMeta) (*calendar.EventDetail, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		meta.Add(slog.Bool("by_uid", args.EventPath == "" && args.UID != ""))

		detail, err := deps.Calendar.GetEvent(ctx, calendar.GetEventRequest{
			EventPath:    args.EventPath,
			CalendarPath: args.CalendarPath,
			UID:          args.UID,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Bool("is_recurring", detail.IsRecurring))
		meta.Add(slog.Int("attendee_count", len(detail.Attendees)))
		return detail, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_create_event",
		Description: "Create a new VEVENT in an Apple iCloud Calendar via CalDAV (auto-selects the default writable calendar if calendar_path is omitted).",
		// Each call creates a new event; not idempotent.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args createEventArgs, meta *toolMeta) (*calendar.EventDetail, error) {
		meta.Add(slog.Bool("has_default_calendar", args.CalendarPath == ""))
		meta.Add(slog.Bool("all_day", args.AllDay))
		meta.Add(slog.Bool("has_rrule", args.RRule != ""))
		meta.Add(slog.Int("attendee_count", len(args.Attendees)))
		meta.Add(slog.Bool("has_reminder", args.ReminderMinutes != nil || len(args.ReminderMinutesList) > 0))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Calendar.CreateEvent(ctx, calendar.CreateEventRequest{
			CalendarPath:        args.CalendarPath,
			Summary:             args.Summary,
			Start:               args.Start,
			End:                 args.End,
			AllDay:              args.AllDay,
			Timezone:            args.Timezone,
			Location:            args.Location,
			Description:         args.Description,
			URL:                 args.URL,
			Status:              args.Status,
			Transparency:        args.Transparency,
			Attendees:           args.Attendees,
			RRule:               args.RRule,
			ReminderMinutes:     args.ReminderMinutes,
			ReminderMinutesList: args.ReminderMinutesList,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_update_event",
		Description: "Non-destructively patch an existing iCloud Calendar event (or a single recurring occurrence via recurrence_id) while preserving Apple-specific properties, supporting ETag locking, and incrementing SEQUENCE.",
		// Not idempotent: every patch advances SEQUENCE.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args updateEventArgs, meta *toolMeta) (*calendar.EventDetail, error) {
		meta.Add(slog.Int("fields_updated", countUpdatedEventFields(args)))
		meta.Add(slog.Bool("single_instance", args.RecurrenceID != ""))
		meta.Add(slog.Bool("has_etag", args.ETag != ""))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Calendar.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath:           args.EventPath,
			RecurrenceID:        args.RecurrenceID,
			ETag:                args.ETag,
			Summary:             args.Summary,
			Start:               args.Start,
			End:                 args.End,
			AllDay:              args.AllDay,
			Timezone:            args.Timezone,
			Location:            args.Location,
			Description:         args.Description,
			URL:                 args.URL,
			Status:              args.Status,
			Transparency:        args.Transparency,
			Attendees:           args.Attendees,
			RRule:               args.RRule,
			ReminderMinutes:     args.ReminderMinutes,
			ReminderMinutesList: args.ReminderMinutesList,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_delete_event",
		Description: "Delete an iCloud Calendar event/series by event_path or uid, or exclude a single recurring occurrence via recurrence_id (EXDATE). Supports dry_run (allowed in read-only mode), ETag locking, and requires delete_series=true before deleting an entire recurring series.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, args deleteEventArgs, meta *toolMeta) (*calendar.DeleteEventResult, error) {
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("delete_series", args.DeleteSeries))
		meta.Add(slog.Bool("single_instance", args.RecurrenceID != ""))
		meta.Add(slog.Bool("by_uid", args.EventPath == "" && args.UID != ""))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Calendar.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath:    args.EventPath,
			CalendarPath: args.CalendarPath,
			UID:          args.UID,
			RecurrenceID: args.RecurrenceID,
			DeleteSeries: args.DeleteSeries,
			DryRun:       args.DryRun,
			ETag:         args.ETag,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.String("action", res.Action))
		meta.Add(slog.Bool("is_recurring", res.IsRecurring))
		meta.Add(slog.Bool("deleted", res.Deleted))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_move_event",
		Description: "Losslessly move an iCloud Calendar event (.ics, including recurrence overrides, alarms, and Apple X-* properties) to another calendar with ETag locking. Supports dry_run (allowed in read-only mode).",
		// Recoverable move, but a cross-calendar fallback mints a fresh UID,
		// so idempotency is not claimed.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args moveEventArgs, meta *toolMeta) (*calendar.MoveEventResult, error) {
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("has_etag", args.ETag != ""))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Calendar.MoveEvent(ctx, calendar.MoveEventRequest{
			EventPath:               args.EventPath,
			DestinationCalendarPath: args.DestinationCalendarPath,
			DryRun:                  args.DryRun,
			ETag:                    args.ETag,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Bool("moved", res.Moved))
		meta.Add(slog.String("move_method", res.Method))
		meta.Add(slog.Bool("uid_reassigned", res.UIDReassigned))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_delete_calendar",
		Description: "Delete an entire Apple iCloud Calendar collection and all its events via CalDAV. Call with dry_run=true first (allowed in read-only mode); requires confirm_calendar_name matching the calendar's display name when dry_run=false, and refuses read-only or last-remaining writable calendars.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, args deleteCalendarArgs, meta *toolMeta) (*calendar.DeleteCalendarResult, error) {
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("has_confirm", args.ConfirmCalendarName != ""))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Calendar.DeleteCalendar(ctx, calendar.DeleteCalendarRequest{
			CalendarPath:        args.CalendarPath,
			ConfirmCalendarName: args.ConfirmCalendarName,
			DryRun:              args.DryRun,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Bool("deleted", res.Deleted))
		meta.Add(slog.Bool("read_only", res.ReadOnly))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "calendar_respond_event",
		Description: "RSVP (accepted, declined, or tentative) to an iCloud Calendar invitation or a single recurring occurrence via recurrence_id by updating your ATTENDEE PARTSTAT.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args respondEventArgs, meta *toolMeta) (*calendar.RespondEventResult, error) {
		meta.Add(slog.Bool("single_instance", args.RecurrenceID != ""))
		meta.Add(slog.Bool("has_etag", args.ETag != ""))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Calendar.RespondEvent(ctx, calendar.RespondEventRequest{
			EventPath:     args.EventPath,
			Response:      args.Response,
			RecurrenceID:  args.RecurrenceID,
			AttendeeEmail: args.AttendeeEmail,
			ETag:          args.ETag,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.String("partstat", res.PartStat))
		return res, nil
	})
}
