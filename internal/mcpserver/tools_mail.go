package mcpserver

import (
	"context"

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
	UnreadOnly      bool   `json:"unread_only,omitempty" jsonschema:"Only return unread messages"`
	FlaggedOnly     bool   `json:"flagged_only,omitempty" jsonschema:"Only return flagged/starred messages"`
	NewslettersOnly bool   `json:"newsletters_only,omitempty" jsonschema:"Only return newsletter/mailing-list messages with List-Unsubscribe or List-ID headers"`
	Limit           int    `json:"limit,omitempty" jsonschema:"Maximum number of messages to return (default 25, max 100)"`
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
	Mailbox   string   `json:"mailbox,omitempty" jsonschema:"Mailbox name or alias (default INBOX)"`
	UIDs      []uint32 `json:"uids" jsonschema:"List of message UIDs to delete"`
	Permanent bool     `json:"permanent,omitempty" jsonschema:"If false (default), moves to Deleted Messages; if true, permanently expunges"`
}

type unsubscribeArgs struct {
	Mailbox      string `json:"mailbox,omitempty" jsonschema:"Mailbox name or alias (default INBOX)"`
	UID          uint32 `json:"uid" jsonschema:"IMAP UID of the newsletter/mailing-list message"`
	DryRun       bool   `json:"dry_run,omitempty" jsonschema:"If true, inspect unsubscribe method and target without executing it"`
	ArchiveAfter bool   `json:"archive_after,omitempty" jsonschema:"If true and automated unsubscribe succeeds, move the message to Archive"`
}

func registerMailTools(srv *mcp.Server, deps Deps) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_list_mailboxes",
		Description: "List all Apple iCloud Mail IMAP mailboxes with special-use roles and optional message/unread counts.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args listMailboxesArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		includeCounts := true
		if args.IncludeCounts != nil {
			includeCounts = *args.IncludeCounts
		}
		mailboxes, err := deps.Mail.ListMailboxes(ctx, includeCounts)
		if err != nil {
			return nil, nil, err
		}
		if mailboxes == nil {
			mailboxes = []mail.Mailbox{}
		}
		return jsonResult(map[string]any{"mailboxes": mailboxes})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_search_messages",
		Description: "Search iCloud Mail messages newest-first with newsletter and one-click unsubscribe detection metadata.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args searchMessagesArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		messages, err := deps.Mail.SearchMessages(ctx, mail.SearchRequest{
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
			Limit:           args.Limit,
		})
		if err != nil {
			return nil, nil, err
		}
		if messages == nil {
			messages = []mail.MessageSummary{}
		}
		return jsonResult(map[string]any{"messages": messages, "count": len(messages)})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_get_message",
		Description: "Fetch a full iCloud email by UID without marking it read by default, including headers, cleaned body text, unsubscribe info, and attachment metadata.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args getMessageArgs) (*mcp.CallToolResult, any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		detail, err := deps.Mail.GetMessage(ctx, mail.GetMessageRequest{
			Mailbox:        args.Mailbox,
			UID:            args.UID,
			MarkAsRead:     args.MarkAsRead,
			IncludeRawHTML: args.IncludeRawHTML,
			MaxBodyChars:   args.MaxBodyChars,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(detail)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_send_message",
		Description: "Send an email via iCloud SMTP (STARTTLS). Supports replying in-thread via in_reply_to and references.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args sendMessageArgs) (*mcp.CallToolResult, any, error) {
		if err := checkSendAllowed(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.SendMessage(ctx, mail.SendMessageRequest{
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
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_create_draft",
		Description: "Save a new email draft directly into the iCloud Mail Drafts mailbox.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args createDraftArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		res, err := deps.Mail.CreateDraft(ctx, mail.CreateDraftRequest{
			To:         args.To,
			Cc:         args.Cc,
			Bcc:        args.Bcc,
			Subject:    args.Subject,
			Body:       args.Body,
			HTMLBody:   args.HTMLBody,
			InReplyTo:  args.InReplyTo,
			References: args.References,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_update_flags",
		Description: "Update read/unread (seen), flagged/starred, or answered flags on one or more iCloud Mail messages by UID.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args updateFlagsArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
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
			return nil, nil, err
		}
		return jsonResult(map[string]any{"updated": true, "uids": args.UIDs})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_move_message",
		Description: "Move one or more iCloud Mail messages by UID to another mailbox (supports aliases like archive, trash, junk, inbox).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args moveMessageArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Mail.MoveMessage(ctx, mail.MoveMessageRequest{
			SourceMailbox:      args.SourceMailbox,
			UIDs:               args.UIDs,
			DestinationMailbox: args.DestinationMailbox,
		}); err != nil {
			return nil, nil, err
		}
		return jsonResult(map[string]any{
			"moved":               true,
			"uids":                args.UIDs,
			"destination_mailbox": args.DestinationMailbox,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_delete_message",
		Description: "Delete iCloud Mail messages by UID: moves to Deleted Messages by default, or permanently expunges when permanent=true.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args deleteMessageArgs) (*mcp.CallToolResult, any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Mail.DeleteMessage(ctx, mail.DeleteMessageRequest{
			Mailbox:   args.Mailbox,
			UIDs:      args.UIDs,
			Permanent: args.Permanent,
		}); err != nil {
			return nil, nil, err
		}
		return jsonResult(map[string]any{
			"deleted":   true,
			"uids":      args.UIDs,
			"permanent": args.Permanent,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mail_unsubscribe",
		Description: "Automatically unsubscribe from a newsletter using RFC 8058 One-Click POST, RFC 2369 mailto, or safely extracting a manual web link. Supports dry_run and archive_after.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args unsubscribeArgs) (*mcp.CallToolResult, any, error) {
		if !args.DryRun {
			if err := checkWritable(deps.Config); err != nil {
				return nil, nil, err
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
			return nil, nil, err
		}
		return jsonResult(res)
	})
}
