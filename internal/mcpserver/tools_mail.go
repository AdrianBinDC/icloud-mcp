package mcpserver

import (
	"context"
	"log/slog"

	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listMailboxesArgs struct {
	IncludeCounts *bool `json:"include_counts,omitempty" jsonschema:"Include total and unseen message counts for each mailbox (default true)"`
}

type searchMessagesArgs struct {
	Mailbox         string `json:"mailbox,omitempty" jsonschema:"IMAP mailbox name or alias like inbox, sent, drafts, trash, archive, junk (default INBOX)"`
	Query           string `json:"query,omitempty" jsonschema:"Free-text search query matching message body or headers"`
	From            string `json:"from,omitempty" jsonschema:"Filter by From header substring"`
	To              string `json:"to,omitempty" jsonschema:"Filter by To header substring"`
	Subject         string `json:"subject,omitempty" jsonschema:"Filter by Subject header substring"`
	Since           string `json:"since,omitempty" jsonschema:"Return messages on or after this date (YYYY-MM-DD or RFC3339)"`
	Before          string `json:"before,omitempty" jsonschema:"Return messages before this date (YYYY-MM-DD or RFC3339)"`
	BeforeUID       uint32 `json:"before_uid,omitempty" jsonschema:"Cursor for UID pagination: only return messages with UID strictly less than before_uid (use next_before_uid from previous page)"`
	SinceUID        uint32 `json:"since_uid,omitempty" jsonschema:"Only return messages with UID strictly greater than since_uid"`
	UnreadOnly      bool   `json:"unread_only,omitempty" jsonschema:"Only return unread messages"`
	FlaggedOnly     bool   `json:"flagged_only,omitempty" jsonschema:"Only return flagged/starred messages"`
	NewslettersOnly bool   `json:"newsletters_only,omitempty" jsonschema:"Only return newsletter/mailing-list messages with List-Unsubscribe or List-ID headers"`
	Mode            string `json:"mode,omitempty" jsonschema:"Payload mode: full (default, includes newsletter headers), lite (UID/from/subject/date/unread only, faster and smaller), or uids_only (UIDs only, no header fetch)"`
	Limit           int    `json:"limit,omitempty" jsonschema:"Maximum items per page (default 25; max 100 for full/lite, max 500 for uids_only)"`
}

type getMessageArgs struct {
	Mailbox        string `json:"mailbox,omitempty" jsonschema:"IMAP mailbox name or alias (default INBOX)"`
	UID            uint32 `json:"uid" jsonschema:"IMAP UID of the message to fetch"`
	MarkAsRead     bool   `json:"mark_as_read,omitempty" jsonschema:"If true, mark the message as read; defaults to false (non-destructive BODY.PEEK)"`
	IncludeRawHTML bool   `json:"include_raw_html,omitempty" jsonschema:"If true, include raw HTML body alongside extracted plain text"`
	MaxBodyChars   int    `json:"max_body_chars,omitempty" jsonschema:"Maximum characters of body text to return (default 20000)"`
}

type sendMessageArgs struct {
	To         []string `json:"to" jsonschema:"Recipient email addresses"`
	Cc         []string `json:"cc,omitempty" jsonschema:"CC email addresses"`
	Bcc        []string `json:"bcc,omitempty" jsonschema:"BCC email addresses"`
	Subject    string   `json:"subject" jsonschema:"Email subject line"`
	Body       string   `json:"body" jsonschema:"Plain-text email body"`
	HTMLBody   string   `json:"html_body,omitempty" jsonschema:"Optional HTML email body"`
	ReplyTo    string   `json:"reply_to,omitempty" jsonschema:"Optional Reply-To email address"`
	InReplyTo  string   `json:"in_reply_to,omitempty" jsonschema:"Optional Message-ID being replied to for threading"`
	References []string `json:"references,omitempty" jsonschema:"Optional list of Message-IDs for thread References header"`
}

type createDraftArgs struct {
	To         []string `json:"to,omitempty" jsonschema:"Optional recipient email addresses"`
	Cc         []string `json:"cc,omitempty" jsonschema:"Optional CC email addresses"`
	Bcc        []string `json:"bcc,omitempty" jsonschema:"Optional BCC email addresses"`
	Subject    string   `json:"subject" jsonschema:"Draft subject line"`
	Body       string   `json:"body" jsonschema:"Plain-text draft body"`
	HTMLBody   string   `json:"html_body,omitempty" jsonschema:"Optional HTML draft body"`
	InReplyTo  string   `json:"in_reply_to,omitempty" jsonschema:"Optional Message-ID being replied to"`
	References []string `json:"references,omitempty" jsonschema:"Optional list of Message-IDs for thread References header"`
}

type updateFlagsArgs struct {
	Mailbox  string   `json:"mailbox,omitempty" jsonschema:"IMAP mailbox name or alias (default INBOX)"`
	UIDs     []uint32 `json:"uids" jsonschema:"List of message UIDs to update"`
	Seen     *bool    `json:"seen,omitempty" jsonschema:"Set true to mark read, false to mark unread"`
	Flagged  *bool    `json:"flagged,omitempty" jsonschema:"Set true to flag/star, false to unflag"`
	Answered *bool    `json:"answered,omitempty" jsonschema:"Set true to mark answered, false to clear"`
}

type moveMessageArgs struct {
	SourceMailbox      string   `json:"source_mailbox,omitempty" jsonschema:"Source mailbox name or alias (default INBOX)"`
	UIDs               []uint32 `json:"uids" jsonschema:"List of message UIDs to move"`
	DestinationMailbox string   `json:"destination_mailbox" jsonschema:"Destination mailbox name or alias (e.g. archive, trash, junk, INBOX)"`
}

type deleteMessageArgs struct {
	Mailbox      string   `json:"mailbox,omitempty" jsonschema:"Mailbox name or alias (default INBOX)"`
	UIDs         []uint32 `json:"uids" jsonschema:"List of message UIDs to delete"`
	Permanent    bool     `json:"permanent,omitempty" jsonschema:"If false (default), moves to Deleted Messages; if true, permanently expunges"`
	DryRun       bool     `json:"dry_run,omitempty" jsonschema:"If true, verify UIDs and preview sender breakdown without deleting"`
	ExpectedFrom string   `json:"expected_from,omitempty" jsonschema:"Optional sender-scope guard: skip any UID whose From header does not contain this substring (case-insensitive)"`
}

type deleteByFilterArgs struct {
	Mailbox         string   `json:"mailbox,omitempty" jsonschema:"Mailbox name or alias (default INBOX)"`
	Query           string   `json:"query,omitempty" jsonschema:"Free-text search filter"`
	From            string   `json:"from,omitempty" jsonschema:"Filter by From header substring (e.g. ecobee.com or hbomax.com)"`
	To              string   `json:"to,omitempty" jsonschema:"Filter by To header substring"`
	Subject         string   `json:"subject,omitempty" jsonschema:"Filter by Subject header substring"`
	Since           string   `json:"since,omitempty" jsonschema:"Match messages on or after date (YYYY-MM-DD or RFC3339)"`
	Before          string   `json:"before,omitempty" jsonschema:"Match messages before date (YYYY-MM-DD or RFC3339)"`
	UnreadOnly      bool     `json:"unread_only,omitempty" jsonschema:"Only match unread messages"`
	FlaggedOnly     bool     `json:"flagged_only,omitempty" jsonschema:"Only match flagged/starred messages"`
	NewslettersOnly bool     `json:"newsletters_only,omitempty" jsonschema:"Only match newsletters (List-Unsubscribe or List-ID)"`
	ExcludeFrom     []string `json:"exclude_from,omitempty" jsonschema:"Optional From substrings to preserve/exclude (e.g. auth.ecobee.com or service.hbomax.com for 2FA/transactional mail)"`
	Permanent       bool     `json:"permanent,omitempty" jsonschema:"If false (default), moves to Deleted Messages; if true, permanently expunges"`
	DryRun          bool     `json:"dry_run,omitempty" jsonschema:"Recommended true first: returns exact total_matched, grouped sender breakdown, and sample subjects without deleting anything"`
	MaxMessages     int      `json:"max_messages,omitempty" jsonschema:"Safety cap on messages deleted per call (default 500, max 2000)"`
}

type moveByFilterArgs struct {
	SourceMailbox      string   `json:"source_mailbox,omitempty" jsonschema:"Source mailbox name or alias (default INBOX)"`
	DestinationMailbox string   `json:"destination_mailbox" jsonschema:"Destination mailbox name or alias (e.g. archive, trash, junk, INBOX)"`
	Query              string   `json:"query,omitempty" jsonschema:"Free-text search filter"`
	From               string   `json:"from,omitempty" jsonschema:"Filter by From header substring"`
	To                 string   `json:"to,omitempty" jsonschema:"Filter by To header substring"`
	Subject            string   `json:"subject,omitempty" jsonschema:"Filter by Subject header substring"`
	Since              string   `json:"since,omitempty" jsonschema:"Match messages on or after date (YYYY-MM-DD or RFC3339)"`
	Before             string   `json:"before,omitempty" jsonschema:"Match messages before date (YYYY-MM-DD or RFC3339)"`
	UnreadOnly         bool     `json:"unread_only,omitempty" jsonschema:"Only match unread messages"`
	FlaggedOnly        bool     `json:"flagged_only,omitempty" jsonschema:"Only match flagged/starred messages"`
	NewslettersOnly    bool     `json:"newsletters_only,omitempty" jsonschema:"Only match newsletters (List-Unsubscribe or List-ID)"`
	ExcludeFrom        []string `json:"exclude_from,omitempty" jsonschema:"Optional From substrings to exclude from the move"`
	DryRun             bool     `json:"dry_run,omitempty" jsonschema:"Recommended true first: returns exact total_matched, grouped sender breakdown, and sample subjects without moving anything"`
	MaxMessages        int      `json:"max_messages,omitempty" jsonschema:"Safety cap on messages moved per call (default 500, max 2000)"`
}

type listMailboxesResult struct {
	Mailboxes []mail.Mailbox `json:"mailboxes"`
}

type updateFlagsResult struct {
	Updated bool     `json:"updated"`
	UIDs    []uint32 `json:"uids"`
}

type moveMessageResult struct {
	Moved              bool     `json:"moved"`
	UIDs               []uint32 `json:"uids"`
	DestinationMailbox string   `json:"destination_mailbox"`
}

type unsubscribeArgs struct {
	Mailbox      string `json:"mailbox,omitempty" jsonschema:"Mailbox name or alias (default INBOX)"`
	UID          uint32 `json:"uid" jsonschema:"IMAP UID of the newsletter/mailing-list message"`
	DryRun       bool   `json:"dry_run,omitempty" jsonschema:"If true, inspect unsubscribe method and target without executing it"`
	ArchiveAfter bool   `json:"archive_after,omitempty" jsonschema:"If true and automated unsubscribe succeeds, move the message to Archive"`
}

func mailboxOrDefault(name string) string {
	if name == "" {
		return "INBOX"
	}
	return name
}

func registerMailTools(srv *mcp.Server, deps Deps) {
	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_list_mailboxes",
		Description: "List all Apple iCloud Mail IMAP mailboxes with special-use roles and optional message/unread counts.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, func(ctx context.Context, args listMailboxesArgs, meta *toolMeta) (listMailboxesResult, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		includeCounts := true
		if args.IncludeCounts != nil {
			includeCounts = *args.IncludeCounts
		}
		meta.Add(slog.Bool("include_counts", includeCounts))

		mailboxes, err := deps.Mail.ListMailboxes(ctx, includeCounts)
		if err != nil {
			return listMailboxesResult{}, err
		}
		if mailboxes == nil {
			mailboxes = []mail.Mailbox{}
		}
		meta.Add(slog.Int("result_count", len(mailboxes)))
		return listMailboxesResult{Mailboxes: mailboxes}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_search_messages",
		Description: "Search iCloud Mail newest-first by UID with total_matched, has_more, before_uid cursor pagination, and mode (full, lite, or uids_only). For bulk delete/move by sender, prefer mail_delete_by_filter or mail_move_by_filter instead of paginating UIDs.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
	}, func(ctx context.Context, args searchMessagesArgs, meta *toolMeta) (*mail.SearchResult, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		mode := args.Mode
		if mode == "" {
			mode = "full"
		}
		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.String("mode", mode))
		meta.Add(slog.Int("limit", args.Limit))
		meta.Add(slog.Bool("has_before_uid", args.BeforeUID > 0))
		meta.Add(slog.Bool("newsletters_only", args.NewslettersOnly))
		meta.Add(slog.Bool("unread_only", args.UnreadOnly))
		meta.Add(slog.Bool("flagged_only", args.FlaggedOnly))
		meta.Add(slog.Bool("has_query", args.Query != ""))
		meta.Add(slog.Bool("has_from", args.From != ""))
		meta.Add(slog.Bool("has_to", args.To != ""))
		meta.Add(slog.Bool("has_subject", args.Subject != ""))
		meta.Add(slog.Bool("has_date_range", args.Since != "" || args.Before != ""))

		page, err := deps.Mail.SearchMessagesPage(ctx, mail.SearchRequest{
			Mailbox:         args.Mailbox,
			Query:           args.Query,
			From:            args.From,
			To:              args.To,
			Subject:         args.Subject,
			Since:           args.Since,
			Before:          args.Before,
			BeforeUID:       args.BeforeUID,
			SinceUID:        args.SinceUID,
			UnreadOnly:      args.UnreadOnly,
			FlaggedOnly:     args.FlaggedOnly,
			NewslettersOnly: args.NewslettersOnly,
			Mode:            args.Mode,
			Limit:           args.Limit,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Int("result_count", page.Count))
		meta.Add(slog.Int("total_matched", page.TotalMatched))
		meta.Add(slog.Bool("has_more", page.HasMore))
		return page, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_get_message",
		Description: "Fetch a full iCloud email by UID without marking it read by default, including headers, cleaned body text, unsubscribe info, and attachment metadata.",
		// Not ReadOnlyHint: mark_as_read=true mutates the message. Repeat
		// calls with identical arguments converge, so it is idempotent.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, args getMessageArgs, meta *toolMeta) (*mail.MessageDetail, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.Bool("mark_as_read", args.MarkAsRead))
		meta.Add(slog.Bool("include_raw_html", args.IncludeRawHTML))
		meta.Add(slog.Int("max_body_chars", args.MaxBodyChars))

		detail, err := deps.Mail.GetMessage(ctx, mail.GetMessageRequest{
			Mailbox:        args.Mailbox,
			UID:            args.UID,
			MarkAsRead:     args.MarkAsRead,
			IncludeRawHTML: args.IncludeRawHTML,
			MaxBodyChars:   args.MaxBodyChars,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Int("body_chars", len(detail.Body)))
		meta.Add(slog.Bool("body_truncated", detail.BodyTruncated))
		meta.Add(slog.Int("attachment_count", len(detail.Attachments)))
		meta.Add(slog.Bool("can_unsubscribe", detail.Unsubscribe.CanUnsubscribe))
		meta.Add(slog.String("unsub_method", detail.Unsubscribe.Method))
		return detail, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_send_message",
		Description: "Send an email via iCloud SMTP (STARTTLS). Supports replying in-thread via in_reply_to and references.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, args sendMessageArgs, meta *toolMeta) (*mail.SendResult, error) {
		meta.Add(slog.Int("to_count", len(args.To)))
		meta.Add(slog.Int("cc_count", len(args.Cc)))
		meta.Add(slog.Int("bcc_count", len(args.Bcc)))
		meta.Add(slog.Bool("has_html", args.HTMLBody != ""))
		meta.Add(slog.Bool("is_reply", args.InReplyTo != ""))

		if err := checkSendAllowed(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Mail.SendMessage(ctx, mail.SendMessageRequest{
			To:         args.To,
			Cc:         args.Cc,
			Bcc:        args.Bcc,
			Subject:    args.Subject,
			Body:       args.Body,
			HTMLBody:   args.HTMLBody,
			ReplyTo:    args.ReplyTo,
			InReplyTo:  args.InReplyTo,
			References: args.References,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_create_draft",
		Description: "Save a new email draft directly into the iCloud Mail Drafts mailbox.",
		// Each call creates a new draft; not idempotent.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, func(ctx context.Context, args createDraftArgs, meta *toolMeta) (*mail.DraftResult, error) {
		meta.Add(slog.Int("to_count", len(args.To)))
		meta.Add(slog.Int("cc_count", len(args.Cc)))
		meta.Add(slog.Int("bcc_count", len(args.Bcc)))
		meta.Add(slog.Bool("has_html", args.HTMLBody != ""))
		meta.Add(slog.Bool("is_reply", args.InReplyTo != ""))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Mail.CreateDraft(ctx, mail.CreateDraftRequest{
			To:         args.To,
			Cc:         args.Cc,
			Bcc:        args.Bcc,
			Subject:    args.Subject,
			Body:       args.Body,
			HTMLBody:   args.HTMLBody,
			InReplyTo:  args.InReplyTo,
			References: args.References,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_update_flags",
		Description: "Update read/unread (seen), flagged/starred, or answered flags on one or more iCloud Mail messages by UID.",
		// Explicit flag values converge on repeat.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true},
	}, func(ctx context.Context, args updateFlagsArgs, meta *toolMeta) (updateFlagsResult, error) {
		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.Int("uid_count", len(args.UIDs)))

		if err := checkWritable(deps.Config); err != nil {
			return updateFlagsResult{}, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Mail.UpdateFlags(ctx, mail.UpdateFlagsRequest{
			Mailbox:  args.Mailbox,
			UIDs:     args.UIDs,
			Seen:     args.Seen,
			Flagged:  args.Flagged,
			Answered: args.Answered,
		}); err != nil {
			return updateFlagsResult{}, err
		}
		return updateFlagsResult{Updated: true, UIDs: args.UIDs}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_move_message",
		Description: "Move one or more iCloud Mail messages by UID to another mailbox (supports aliases like archive, trash, junk, inbox).",
		// Recoverable move: not destructive. Repeat calls error once the
		// UIDs are gone, so idempotency is not claimed.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args moveMessageArgs, meta *toolMeta) (moveMessageResult, error) {
		meta.Add(slog.String("source_mailbox", mailboxOrDefault(args.SourceMailbox)))
		meta.Add(slog.String("destination_mailbox", args.DestinationMailbox))
		meta.Add(slog.Int("uid_count", len(args.UIDs)))

		if err := checkWritable(deps.Config); err != nil {
			return moveMessageResult{}, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Mail.MoveMessage(ctx, mail.MoveMessageRequest{
			SourceMailbox:      args.SourceMailbox,
			UIDs:               args.UIDs,
			DestinationMailbox: args.DestinationMailbox,
		}); err != nil {
			return moveMessageResult{}, err
		}
		return moveMessageResult{
			Moved:              true,
			UIDs:               args.UIDs,
			DestinationMailbox: args.DestinationMailbox,
		}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_delete_message",
		Description: "Delete specific iCloud Mail messages by UID (moves to Deleted Messages by default, or expunges when permanent=true). Supports dry_run, expected_from sender-scope guard, and reports exact deleted/missing/skipped UIDs. For bulk sender cleanup, use mail_delete_by_filter instead.",
		// Destructive: permanent=true expunges. The annotation is static, so
		// the permanent-capable path governs even though the default is a
		// recoverable move to Deleted Messages.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, args deleteMessageArgs, meta *toolMeta) (*mail.DeleteResult, error) {
		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.Int("uid_count", len(args.UIDs)))
		meta.Add(slog.Bool("permanent", args.Permanent))
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("has_expected_from", args.ExpectedFrom != ""))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.DeleteMessageWithResult(ctx, mail.DeleteMessageRequest{
			Mailbox:      args.Mailbox,
			UIDs:         args.UIDs,
			Permanent:    args.Permanent,
			DryRun:       args.DryRun,
			ExpectedFrom: args.ExpectedFrom,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Int("deleted_count", res.DeletedCount))
		meta.Add(slog.Int("missing_count", len(res.MissingUIDs)))
		meta.Add(slog.Int("skipped_count", len(res.SkippedUIDs)))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_delete_by_filter",
		Description: "Server-side bulk delete matching a filter (e.g. from a sender) without enumerating UIDs in context. Always call with dry_run=true first to inspect exact total_matched and sender breakdown (including transactional/2FA addresses you can protect via exclude_from), then call with dry_run=false.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, args deleteByFilterArgs, meta *toolMeta) (*mail.BulkActionResult, error) {
		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("permanent", args.Permanent))
		meta.Add(slog.Bool("has_from", args.From != ""))
		meta.Add(slog.Bool("has_query", args.Query != ""))
		meta.Add(slog.Bool("newsletters_only", args.NewslettersOnly))
		meta.Add(slog.Int("exclude_from_count", len(args.ExcludeFrom)))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.DeleteByFilter(ctx, mail.BulkFilterRequest{
			Mailbox:         args.Mailbox,
			Query:           args.Query,
			From:            args.From,
			To:              args.To,
			Subject:         args.Subject,
			Since:           args.Since,
			Before:          args.Before,
			UnreadOnly:      args.UnreadOnly,
			FlaggedOnly:     args.FlaggedOnly,
			NewslettersOnly: args.NewslettersOnly,
			ExcludeFrom:     args.ExcludeFrom,
			Permanent:       args.Permanent,
			DryRun:          args.DryRun,
			MaxMessages:     args.MaxMessages,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Int("total_matched", res.TotalMatched))
		meta.Add(slog.Int("excluded_count", res.ExcludedCount))
		meta.Add(slog.Int("affected_count", res.AffectedCount))
		meta.Add(slog.Bool("truncated", res.Truncated))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_move_by_filter",
		Description: "Server-side bulk move matching a filter to destination_mailbox (e.g. archive, trash, junk) without enumerating UIDs in context. Call with dry_run=true first to preview total_matched and sender breakdown.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, func(ctx context.Context, args moveByFilterArgs, meta *toolMeta) (*mail.BulkActionResult, error) {
		meta.Add(slog.String("source_mailbox", mailboxOrDefault(args.SourceMailbox)))
		meta.Add(slog.String("destination_mailbox", args.DestinationMailbox))
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("has_from", args.From != ""))
		meta.Add(slog.Bool("has_query", args.Query != ""))
		meta.Add(slog.Bool("newsletters_only", args.NewslettersOnly))
		meta.Add(slog.Int("exclude_from_count", len(args.ExcludeFrom)))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.MoveByFilter(ctx, mail.BulkFilterRequest{
			Mailbox:            args.SourceMailbox,
			DestinationMailbox: args.DestinationMailbox,
			Query:              args.Query,
			From:               args.From,
			To:                 args.To,
			Subject:            args.Subject,
			Since:              args.Since,
			Before:             args.Before,
			UnreadOnly:         args.UnreadOnly,
			FlaggedOnly:        args.FlaggedOnly,
			NewslettersOnly:    args.NewslettersOnly,
			ExcludeFrom:        args.ExcludeFrom,
			DryRun:             args.DryRun,
			MaxMessages:        args.MaxMessages,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Int("total_matched", res.TotalMatched))
		meta.Add(slog.Int("excluded_count", res.ExcludedCount))
		meta.Add(slog.Int("affected_count", res.AffectedCount))
		meta.Add(slog.Bool("truncated", res.Truncated))
		return res, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "mail_unsubscribe",
		Description: "Automatically unsubscribe from a newsletter using RFC 8058 One-Click POST, RFC 2369 mailto, or safely extracting a manual web link. Supports dry_run and archive_after.",
		// External side effect (One-Click POST / mailto), not a deletion.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
	}, func(ctx context.Context, args unsubscribeArgs, meta *toolMeta) (*mail.UnsubscribeResult, error) {
		meta.Add(slog.String("mailbox", mailboxOrDefault(args.Mailbox)))
		meta.Add(slog.Bool("dry_run", args.DryRun))
		meta.Add(slog.Bool("archive_after", args.ArchiveAfter))

		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, err
			}
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.Unsubscribe(ctx, mail.UnsubscribeRequest{
			Mailbox:      args.Mailbox,
			UID:          args.UID,
			DryRun:       args.DryRun,
			ArchiveAfter: args.ArchiveAfter,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.String("unsub_status", res.Status))
		meta.Add(slog.String("unsub_method", res.Method))
		meta.Add(slog.Bool("archived", res.Archived))
		return res, nil
	})
}
