package mcpserver

import (
	"context"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listCalendarsArgs struct{}

type listEventsArgs struct {
	CalendarPath string `json:"calendar_path,omitempty" jsonschema:"Optional CalDAV calendar path; queries all event calendars if omitted"`
	Start        string `json:"start,omitempty" jsonschema:"Start of window (RFC3339 or YYYY-MM-DD; defaults to now)"`
	End          string `json:"end,omitempty" jsonschema:"End of window (RFC3339 or YYYY-MM-DD; defaults to start + 7 days)"`
	Query        string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter across summary, description, location, and attendees"`
}

type getEventArgs struct {
	EventPath    string `json:"event_path,omitempty" jsonschema:"Direct CalDAV resource path of the event (.ics)"`
	CalendarPath string `json:"calendar_path,omitempty" jsonschema:"Calendar path to search when looking up by uid"`
	UID          string `json:"uid,omitempty" jsonschema:"Event UID (used with calendar_path if event_path is omitted)"`
}

type createEventArgs struct {
	CalendarPath    string   `json:"calendar_path" jsonschema:"Target CalDAV calendar path (from calendar_list_calendars)"`
	Summary         string   `json:"summary" jsonschema:"Event title/summary"`
	Start           string   `json:"start" jsonschema:"Event start time (RFC3339, or YYYY-MM-DD when all_day=true)"`
	End             string   `json:"end" jsonschema:"Event end time (RFC3339, or YYYY-MM-DD when all_day=true)"`
	AllDay          bool     `json:"all_day,omitempty" jsonschema:"Whether this is an all-day event"`
	Timezone        string   `json:"timezone,omitempty" jsonschema:"Optional IANA timezone (e.g. America/New_York)"`
	Location        string   `json:"location,omitempty" jsonschema:"Optional event location"`
	Description     string   `json:"description,omitempty" jsonschema:"Optional event description/notes"`
	URL             string   `json:"url,omitempty" jsonschema:"Optional URL associated with the event"`
	Attendees       []string `json:"attendees,omitempty" jsonschema:"Optional list of attendee email addresses"`
	RRule           string   `json:"rrule,omitempty" jsonschema:"Optional RFC 5545 recurrence rule (e.g. FREQ=WEEKLY;BYDAY=MO,WE)"`
	ReminderMinutes *int     `json:"reminder_minutes,omitempty" jsonschema:"Optional reminder alert minutes before start (e.g. 15)"`
}

type updateEventArgs struct {
	EventPath       string   `json:"event_path" jsonschema:"CalDAV resource path of the existing event to patch"`
	Summary         *string  `json:"summary,omitempty" jsonschema:"Updated event title/summary"`
	Start           *string  `json:"start,omitempty" jsonschema:"Updated start time (RFC3339 or YYYY-MM-DD)"`
	End             *string  `json:"end,omitempty" jsonschema:"Updated end time (RFC3339 or YYYY-MM-DD)"`
	AllDay          *bool    `json:"all_day,omitempty" jsonschema:"Updated all-day flag"`
	Timezone        *string  `json:"timezone,omitempty" jsonschema:"Updated IANA timezone"`
	Location        *string  `json:"location,omitempty" jsonschema:"Updated location (empty string clears)"`
	Description     *string  `json:"description,omitempty" jsonschema:"Updated description (empty string clears)"`
	URL             *string  `json:"url,omitempty" jsonschema:"Updated URL (empty string clears)"`
	Attendees       []string `json:"attendees,omitempty" jsonschema:"Replacement attendee emails (omit to leave unchanged, empty array to clear)"`
	RRule           *string  `json:"rrule,omitempty" jsonschema:"Updated RRULE (empty string clears recurrence)"`
	ReminderMinutes *int     `json:"reminder_minutes,omitempty" jsonschema:"Updated reminder minutes before start"`
}

type deleteEventArgs struct {
	EventPath string `json:"event_path" jsonschema:"CalDAV resource path of the event to delete"`
}

func registerCalendarTools(srv *mcp.Server, deps Deps) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_list_calendars",
		Description: "List all VEVENT-capable Apple iCloud Calendars (excludes scheduling inbox/outbox and legacy VTODO lists).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ listCalendarsArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		cals, err := deps.Calendar.ListCalendars(ctx)
		if err != nil {
			return nil, nil, err
		}
		if cals == nil {
			cals = []calendar.Calendar{}
		}
		return jsonResult(map[string]any{"calendars": cals})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_list_events",
		Description: "Query Apple iCloud Calendar events in a time window with RFC 5545 RRULE recurrence expansion into concrete occurrences.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args listEventsArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		events, err := deps.Calendar.ListEvents(ctx, calendar.ListEventsRequest{
			CalendarPath: args.CalendarPath,
			Start:        args.Start,
			End:          args.End,
			Query:        args.Query,
		})
		if err != nil {
			return nil, nil, err
		}
		if events == nil {
			events = []calendar.EventSummary{}
		}
		return jsonResult(map[string]any{"events": events, "count": len(events)})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_get_event",
		Description: "Fetch full details of a single iCloud Calendar event by event_path or by calendar_path + uid.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args getEventArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		detail, err := deps.Calendar.GetEvent(ctx, calendar.GetEventRequest{
			EventPath:    args.EventPath,
			CalendarPath: args.CalendarPath,
			UID:          args.UID,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(detail)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_create_event",
		Description: "Create a new VEVENT in an Apple iCloud Calendar via CalDAV.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args createEventArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		created, err := deps.Calendar.CreateEvent(ctx, calendar.CreateEventRequest{
			CalendarPath:    args.CalendarPath,
			Summary:         args.Summary,
			Start:           args.Start,
			End:             args.End,
			AllDay:          args.AllDay,
			Timezone:        args.Timezone,
			Location:        args.Location,
			Description:     args.Description,
			URL:             args.URL,
			Attendees:       args.Attendees,
			RRule:           args.RRule,
			ReminderMinutes: args.ReminderMinutes,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(created)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_update_event",
		Description: "Non-destructively patch an existing iCloud Calendar event while preserving Apple-specific properties and incrementing SEQUENCE.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args updateEventArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		updated, err := deps.Calendar.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath:       args.EventPath,
			Summary:         args.Summary,
			Start:           args.Start,
			End:             args.End,
			AllDay:          args.AllDay,
			Timezone:        args.Timezone,
			Location:        args.Location,
			Description:     args.Description,
			URL:             args.URL,
			Attendees:       args.Attendees,
			RRule:           args.RRule,
			ReminderMinutes: args.ReminderMinutes,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(updated)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "calendar_delete_event",
		Description: "Delete an iCloud Calendar event by its CalDAV event_path.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args deleteEventArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Calendar.DeleteEvent(ctx, args.EventPath); err != nil {
			return nil, nil, err
		}
		return jsonResult(map[string]any{"deleted": true, "event_path": args.EventPath})
	})
}
