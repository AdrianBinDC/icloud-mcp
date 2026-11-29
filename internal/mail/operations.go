package mail

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Mailbox describes an IMAP mailbox and its optional message counts.
type Mailbox struct {
	Name        string   `json:"name"`
	Delimiter   string   `json:"delimiter"`
	Role        string   `json:"role"`
	Attributes  []string `json:"attributes,omitempty"`
	NumMessages *uint32  `json:"num_messages,omitempty"`
	NumUnseen   *uint32  `json:"num_unseen,omitempty"`
}

// SearchRequest specifies filters, cursor pagination, and payload mode for SearchMessages/SearchMessagesPage.
type SearchRequest struct {
	Mailbox         string `json:"mailbox,omitempty"`
	Query           string `json:"query,omitempty"`
	From            string `json:"from,omitempty"`
	To              string `json:"to,omitempty"`
	Subject         string `json:"subject,omitempty"`
	Since           string `json:"since,omitempty"`
	Before          string `json:"before,omitempty"`
	BeforeUID       uint32 `json:"before_uid,omitempty"`
	SinceUID        uint32 `json:"since_uid,omitempty"`
	UnreadOnly      bool   `json:"unread_only,omitempty"`
	FlaggedOnly     bool   `json:"flagged_only,omitempty"`
	NewslettersOnly bool   `json:"newsletters_only,omitempty"`
	Mode            string `json:"mode,omitempty"` // "full" (default), "lite", or "uids_only"
	Limit           int    `json:"limit,omitempty"`
}

// SearchResult is the paginated response returned by SearchMessagesPage.
type SearchResult struct {
	Mailbox       string           `json:"mailbox"`
	Mode          string           `json:"mode"`
	Count         int              `json:"count"`
	TotalMatched  int              `json:"total_matched"`
	HasMore       bool             `json:"has_more"`
	NextBeforeUID uint32           `json:"next_before_uid,omitempty"`
	Messages      []MessageSummary `json:"messages,omitempty"`
	UIDs          []uint32         `json:"uids,omitempty"`
}

// MessageSummary is a lightweight message metadata record returned by SearchMessages.
type MessageSummary struct {
	UID                    uint32   `json:"uid"`
	Mailbox                string   `json:"mailbox,omitempty"`
	From                   string   `json:"from,omitempty"`
	To                     []string `json:"to,omitempty"`
	Subject                string   `json:"subject,omitempty"`
	Date                   string   `json:"date,omitempty"`
	SizeBytes              int64    `json:"size_bytes,omitempty"`
	Flags                  []string `json:"flags,omitempty"`
	Unread                 bool     `json:"unread,omitempty"`
	Flagged                bool     `json:"flagged,omitempty"`
	IsNewsletter           bool     `json:"is_newsletter,omitempty"`
	HasOneClickUnsubscribe bool     `json:"has_one_click_unsubscribe,omitempty"`
	ListID                 string   `json:"list_id,omitempty"`
}

// GetMessageRequest specifies arguments for GetMessage.
type GetMessageRequest struct {
	Mailbox        string `json:"mailbox,omitempty"`
	UID            uint32 `json:"uid"`
	MarkAsRead     bool   `json:"mark_as_read,omitempty"`
	IncludeRawHTML bool   `json:"include_raw_html,omitempty"`
	MaxBodyChars   int    `json:"max_body_chars,omitempty"`
}

// MessageDetail contains full headers, extracted body text, unsubscribe metadata, and attachments.
type MessageDetail struct {
	UID           uint32           `json:"uid"`
	Mailbox       string           `json:"mailbox"`
	From          string           `json:"from"`
	To            []string         `json:"to,omitempty"`
	Cc            []string         `json:"cc,omitempty"`
	ReplyTo       []string         `json:"reply_to,omitempty"`
	Subject       string           `json:"subject"`
	Date          string           `json:"date"`
	MessageID     string           `json:"message_id,omitempty"`
	InReplyTo     string           `json:"in_reply_to,omitempty"`
	References    []string         `json:"references,omitempty"`
	Flags         []string         `json:"flags,omitempty"`
	SizeBytes     int64            `json:"size_bytes"`
	Body          string           `json:"body"`
	BodyTruncated bool             `json:"body_truncated,omitempty"`
	RawHTML       string           `json:"raw_html,omitempty"`
	Unsubscribe   UnsubscribeInfo  `json:"unsubscribe"`
	Attachments   []AttachmentInfo `json:"attachments,omitempty"`
}

// SendMessageRequest specifies arguments for SendMessage.
type SendMessageRequest struct {
	To         []string `json:"to"`
	Cc         []string `json:"cc,omitempty"`
	Bcc        []string `json:"bcc,omitempty"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	HTMLBody   string   `json:"html_body,omitempty"`
	ReplyTo    string   `json:"reply_to,omitempty"`
	InReplyTo  string   `json:"in_reply_to,omitempty"`
	References []string `json:"references,omitempty"`
}

// SendResult describes a sent message.
type SendResult struct {
	MessageID string   `json:"message_id"`
	From      string   `json:"from"`
	To        []string `json:"to"`
	Cc        []string `json:"cc,omitempty"`
	BccCount  int      `json:"bcc_count,omitempty"`
	Subject   string   `json:"subject"`
	Sent      bool     `json:"sent"`
}

// CreateDraftRequest specifies arguments for CreateDraft.
type CreateDraftRequest struct {
	To         []string `json:"to,omitempty"`
	Cc         []string `json:"cc,omitempty"`
	Bcc        []string `json:"bcc,omitempty"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	HTMLBody   string   `json:"html_body,omitempty"`
	InReplyTo  string   `json:"in_reply_to,omitempty"`
	References []string `json:"references,omitempty"`
}

// DraftResult describes a newly appended IMAP draft.
type DraftResult struct {
	Mailbox   string `json:"mailbox"`
	UID       uint32 `json:"uid,omitempty"`
	MessageID string `json:"message_id"`
	Subject   string `json:"subject"`
}

// UpdateFlagsRequest specifies flag updates for UpdateFlags.
type UpdateFlagsRequest struct {
	Mailbox  string   `json:"mailbox,omitempty"`
	UIDs     []uint32 `json:"uids"`
	Seen     *bool    `json:"seen,omitempty"`
	Flagged  *bool    `json:"flagged,omitempty"`
	Answered *bool    `json:"answered,omitempty"`
}

// MoveMessageRequest specifies arguments for MoveMessage.
type MoveMessageRequest struct {
	SourceMailbox      string   `json:"source_mailbox,omitempty"`
	UIDs               []uint32 `json:"uids"`
	DestinationMailbox string   `json:"destination_mailbox"`
}

// DeleteMessageRequest specifies arguments for DeleteMessage / DeleteMessageWithResult.
type DeleteMessageRequest struct {
	Mailbox      string   `json:"mailbox,omitempty"`
	UIDs         []uint32 `json:"uids"`
	Permanent    bool     `json:"permanent,omitempty"`
	DryRun       bool     `json:"dry_run,omitempty"`
	ExpectedFrom string   `json:"expected_from,omitempty"`
}

// DeleteResult reports exact per-UID outcomes for a UID-based delete call.
type DeleteResult struct {
	Mailbox      string        `json:"mailbox"`
	Destination  string        `json:"destination,omitempty"`
	Permanent    bool          `json:"permanent,omitempty"`
	DryRun       bool          `json:"dry_run,omitempty"`
	Requested    int           `json:"requested"`
	DeletedCount int           `json:"deleted_count"`
	DeletedUIDs  []uint32      `json:"deleted_uids,omitempty"`
	MissingUIDs  []uint32      `json:"missing_uids,omitempty"`
	SkippedUIDs  []uint32      `json:"skipped_uids,omitempty"`
	Senders      []SenderCount `json:"senders,omitempty"`
}

// ListMailboxes returns all IMAP mailboxes with special-use roles and optional message/unseen counts.
func (s *Service) ListMailboxes(ctx context.Context, includeCounts bool) ([]Mailbox, error) {
	var result []Mailbox
	err := s.withIMAP(ctx, func(c *imapclient.Client) error {
		listed, err := listAllMailboxes(c, includeCounts)
		if err != nil {
			return fmt.Errorf("IMAP LIST: %w", err)
		}

		result = make([]Mailbox, 0, len(listed))
		for _, item := range listed {
			var delim string
			if item.Delim != 0 {
				delim = string(item.Delim)
			}
			attrs := make([]string, 0, len(item.Attrs))
			for _, a := range item.Attrs {
				attrs = append(attrs, string(a))
			}

			mb := Mailbox{
				Name:       item.Mailbox,
				Delimiter:  delim,
				Role:       mailboxRole(item),
				Attributes: attrs,
			}

			if includeCounts && !hasMailboxAttr(item.Attrs, imap.MailboxAttrNoSelect) && !hasMailboxAttr(item.Attrs, imap.MailboxAttrNonExistent) {
				status := item.Status
				if status == nil {
					if st, stErr := c.Status(item.Mailbox, &imap.StatusOptions{
						NumMessages: true,
						NumUnseen:   true,
					}).Wait(); stErr == nil {
						status = st
					}
				}
				if status != nil {
					mb.NumMessages = status.NumMessages
					mb.NumUnseen = status.NumUnseen
				}
			}

			result = append(result, mb)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// SearchMessages returns the messages slice from SearchMessagesPage.
func (s *Service) SearchMessages(ctx context.Context, req SearchRequest) ([]MessageSummary, error) {
	page, err := s.SearchMessagesPage(ctx, req)
	if err != nil {
		return nil, err
	}
	if page.Messages == nil {
		return []MessageSummary{}, nil
	}
	return page.Messages, nil
}

// SearchMessagesPage searches messages via IMAP UID SEARCH, sorts descending by UID,
// applies before_uid/since_uid cursor boundaries, and returns exact total_matched, has_more,
// next_before_uid, and either full summaries, lite summaries, or UIDs only.
func (s *Service) SearchMessagesPage(ctx context.Context, req SearchRequest) (*SearchResult, error) {
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "full"
	}
	switch mode {
	case "full", "lite", "uids_only":
	default:
		return nil, fmt.Errorf("invalid search mode %q: must be full, lite, or uids_only", req.Mode)
	}

	maxLimit := 100
	if mode == "uids_only" {
		maxLimit = 500
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 25
	} else if limit > maxLimit {
		limit = maxLimit
	}

	criteria, err := buildSearchCriteria(req)
	if err != nil {
		return nil, err
	}

	var result *SearchResult
	err = s.withIMAP(ctx, func(c *imapclient.Client) error {
		mailbox, err := resolveMailbox(c, req.Mailbox)
		if err != nil {
			return err
		}
		if _, err := c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
			return fmt.Errorf("select mailbox %q: %w", mailbox, err)
		}

		searchData, err := c.UIDSearch(criteria, nil).Wait()
		if err != nil {
			return fmt.Errorf("UID SEARCH in %q: %w", mailbox, err)
		}

		rawUIDs := searchData.AllUIDs()
		filtered := make([]imap.UID, 0, len(rawUIDs))
		for _, uid := range rawUIDs {
			u := uint32(uid)
			if req.BeforeUID > 0 && u >= req.BeforeUID {
				continue
			}
			if req.SinceUID > 0 && u <= req.SinceUID {
				continue
			}
			filtered = append(filtered, uid)
		}

		// Sort newest (highest UID) first so cursor pagination by UID is strictly deterministic.
		sort.Slice(filtered, func(i, j int) bool {
			return filtered[i] > filtered[j]
		})

		if req.NewslettersOnly {
			// iCloud IMAP rejects UID SEARCH HEADER on List-Unsubscribe / List-ID with
			// NO [UNAVAILABLE] Unexpected exception, so filter client-side in newest-first
			// chunks, stopping once we have limit+1 matches to determine has_more accurately.
			filtered, err = filterNewsletterUIDs(ctx, c, filtered, limit+1, newsletterScanBatchSize)
			if err != nil {
				return fmt.Errorf("filter newsletter headers in %q: %w", mailbox, err)
			}
		}

		totalMatched := len(filtered)
		hasMore := totalMatched > limit
		pageUIDs := filtered
		if hasMore {
			pageUIDs = filtered[:limit]
		}

		var nextBeforeUID uint32
		if hasMore && len(pageUIDs) > 0 {
			nextBeforeUID = uint32(pageUIDs[len(pageUIDs)-1])
		}

		res := &SearchResult{
			Mailbox:       mailbox,
			Mode:          mode,
			Count:         len(pageUIDs),
			TotalMatched:  totalMatched,
			HasMore:       hasMore,
			NextBeforeUID: nextBeforeUID,
		}

		if len(pageUIDs) == 0 {
			if mode == "uids_only" {
				res.UIDs = []uint32{}
			} else {
				res.Messages = []MessageSummary{}
			}
			result = res
			return nil
		}

		if mode == "uids_only" {
			outUIDs := make([]uint32, len(pageUIDs))
			for i, u := range pageUIDs {
				outUIDs[i] = uint32(u)
			}
			res.UIDs = outUIDs
			result = res
			return nil
		}

		var headerSection *imap.FetchItemBodySection
		fetchOpts := &imap.FetchOptions{
			UID:          true,
			Flags:        true,
			InternalDate: true,
			Envelope:     true,
		}
		if mode == "full" {
			headerSection = &imap.FetchItemBodySection{
				Specifier:    imap.PartSpecifierHeader,
				HeaderFields: []string{"LIST-UNSUBSCRIBE", "LIST-UNSUBSCRIBE-POST", "LIST-ID"},
				Peek:         true,
			}
			fetchOpts.RFC822Size = true
			fetchOpts.BodySection = []*imap.FetchItemBodySection{headerSection}
		}

		uidSet := imap.UIDSetNum(pageUIDs...)
		fetched, err := c.Fetch(uidSet, fetchOpts).Collect()
		if err != nil {
			return fmt.Errorf("FETCH summaries in %q: %w", mailbox, err)
		}

		summaries := make([]MessageSummary, 0, len(fetched))
		for _, msg := range fetched {
			if mode == "lite" {
				summaries = append(summaries, buildLiteMessageSummary(msg))
			} else {
				summaries = append(summaries, buildMessageSummary(mailbox, msg, headerSection))
			}
		}

		sort.Slice(summaries, func(i, j int) bool {
			return summaries[i].UID > summaries[j].UID
		})
		res.Messages = summaries
		res.Count = len(summaries)
		result = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func buildLiteMessageSummary(msg *imapclient.FetchMessageBuffer) MessageSummary {
	seen := false
	flagged := false
	for _, f := range msg.Flags {
		if f == imap.FlagSeen {
			seen = true
		}
		if f == imap.FlagFlagged {
			flagged = true
		}
	}
	summary := MessageSummary{
		UID:     uint32(msg.UID),
		Unread:  !seen,
		Flagged: flagged,
	}
	if msg.Envelope != nil {
		summary.Subject = msg.Envelope.Subject
		if len(msg.Envelope.From) > 0 {
			summary.From = formatIMAPAddresses(msg.Envelope.From)
		}
		if !msg.Envelope.Date.IsZero() {
			summary.Date = msg.Envelope.Date.UTC().Format(time.RFC3339)
		}
	}
	if summary.Date == "" && !msg.InternalDate.IsZero() {
		summary.Date = msg.InternalDate.UTC().Format(time.RFC3339)
	}
	return summary
}

func buildSearchCriteria(req SearchRequest) (*imap.SearchCriteria, error) {
	c := &imap.SearchCriteria{}
	if q := strings.TrimSpace(req.Query); q != "" {
		c.Text = append(c.Text, q)
	}
	if from := strings.TrimSpace(req.From); from != "" {
		c.Header = append(c.Header, imap.SearchCriteriaHeaderField{Key: "From", Value: from})
	}
	if to := strings.TrimSpace(req.To); to != "" {
		c.Header = append(c.Header, imap.SearchCriteriaHeaderField{Key: "To", Value: to})
	}
	if subj := strings.TrimSpace(req.Subject); subj != "" {
		c.Header = append(c.Header, imap.SearchCriteriaHeaderField{Key: "Subject", Value: subj})
	}
	if since := strings.TrimSpace(req.Since); since != "" {
		t, err := parseSearchDate(since)
		if err != nil {
			return nil, fmt.Errorf("invalid since date %q: %w", since, err)
		}
		c.Since = t
	}
	if before := strings.TrimSpace(req.Before); before != "" {
		t, err := parseSearchDate(before)
		if err != nil {
			return nil, fmt.Errorf("invalid before date %q: %w", before, err)
		}
		c.Before = t
	}
	if req.UnreadOnly {
		c.NotFlag = append(c.NotFlag, imap.FlagSeen)
	}
	if req.FlaggedOnly {
		c.Flag = append(c.Flag, imap.FlagFlagged)
	}
	// Note: req.NewslettersOnly is intentionally NOT added to IMAP SEARCH criteria.
	// iCloud's IMAP server crashes with "NO [UNAVAILABLE] Unexpected exception" on
	// UID SEARCH HEADER queries for List-Unsubscribe or List-ID. Callers filter
	// newsletter headers client-side via BODY.PEEK[HEADER.FIELDS (LIST-UNSUBSCRIBE LIST-ID)].
	return c, nil
}

// newsletterScanBatchSize is the UID batch size used when scanning headers client-side
// for NewslettersOnly. Kept as a package variable so unit tests can exercise multi-chunk scans.
var newsletterScanBatchSize = imapBatchSize

func newsletterHeaderSection() *imap.FetchItemBodySection {
	return &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"LIST-UNSUBSCRIBE", "LIST-ID"},
		Peek:         true,
	}
}

func extractHeaderBytes(msg *imapclient.FetchMessageBuffer, section *imap.FetchItemBodySection) []byte {
	headerBytes := msg.FindBodySection(section)
	if len(headerBytes) == 0 && len(msg.BodySection) > 0 {
		headerBytes = msg.BodySection[0].Bytes
	}
	return headerBytes
}

func hasNewsletterHeaders(headerBytes []byte) bool {
	if len(headerBytes) == 0 {
		return false
	}
	mh := parseHeaderBlock(headerBytes)
	listUnsub := strings.TrimSpace(strings.Join(mh.Values("List-Unsubscribe"), ", "))
	listID := strings.TrimSpace(mh.Get("List-Id"))
	return listUnsub != "" || listID != ""
}

// filterNewsletterUIDs filters candidate UIDs client-side by peeking List-Unsubscribe
// and List-ID headers in batches, preserving candidate order. If stopAfter > 0, scanning
// stops once at least stopAfter matching UIDs have been collected.
func filterNewsletterUIDs(
	ctx context.Context,
	c *imapclient.Client,
	candidates []imap.UID,
	stopAfter int,
	batchSize int,
) ([]imap.UID, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = imapBatchSize
	}

	headerSection := newsletterHeaderSection()
	fetchOpts := &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{headerSection},
	}

	matched := make([]imap.UID, 0)
	for i := 0; i < len(candidates); i += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := i + batchSize
		if end > len(candidates) {
			end = len(candidates)
		}
		chunk := candidates[i:end]

		fetched, err := c.Fetch(imap.UIDSetNum(chunk...), fetchOpts).Collect()
		if err != nil {
			return nil, err
		}

		isNews := make(map[imap.UID]bool, len(fetched))
		for _, msg := range fetched {
			if hasNewsletterHeaders(extractHeaderBytes(msg, headerSection)) {
				isNews[msg.UID] = true
			}
		}

		// Preserve candidates' descending UID order regardless of IMAP FETCH response order.
		for _, uid := range chunk {
			if isNews[uid] {
				matched = append(matched, uid)
			}
		}

		if stopAfter > 0 && len(matched) >= stopAfter {
			break
		}
	}
	return matched, nil
}

func parseSearchDate(raw string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("expected YYYY-MM-DD or RFC3339")
}

func buildMessageSummary(mailbox string, msg *imapclient.FetchMessageBuffer, headerSection *imap.FetchItemBodySection) MessageSummary {
	flags := make([]string, 0, len(msg.Flags))
	seen := false
	flagged := false
	for _, f := range msg.Flags {
		flags = append(flags, string(f))
		if f == imap.FlagSeen {
			seen = true
		}
		if f == imap.FlagFlagged {
			flagged = true
		}
	}

	summary := MessageSummary{
		UID:       uint32(msg.UID),
		Mailbox:   mailbox,
		SizeBytes: msg.RFC822Size,
		Flags:     flags,
		Unread:    !seen,
		Flagged:   flagged,
	}

	if msg.Envelope != nil {
		summary.Subject = msg.Envelope.Subject
		if len(msg.Envelope.From) > 0 {
			summary.From = formatIMAPAddresses(msg.Envelope.From)
		}
		for _, addr := range msg.Envelope.To {
			if formatted := formatIMAPAddress(addr); formatted != "" {
				summary.To = append(summary.To, formatted)
			}
		}
		if !msg.Envelope.Date.IsZero() {
			summary.Date = msg.Envelope.Date.UTC().Format(time.RFC3339)
		}
	}
	if summary.Date == "" && !msg.InternalDate.IsZero() {
		summary.Date = msg.InternalDate.UTC().Format(time.RFC3339)
	}

	headerBytes := extractHeaderBytes(msg, headerSection)
	if len(headerBytes) > 0 {
		mh := parseHeaderBlock(headerBytes)
		listUnsub := strings.Join(mh.Values("List-Unsubscribe"), ", ")
		listUnsubPost := strings.Join(mh.Values("List-Unsubscribe-Post"), "; ")
		listID := strings.TrimSpace(mh.Get("List-Id"))

		summary.ListID = listID
		if strings.TrimSpace(listUnsub) != "" || listID != "" {
			summary.IsNewsletter = true
		}
		httpsURLs, _ := parseListUnsubscribeHeader(listUnsub)
		summary.HasOneClickUnsubscribe = hasOneClickPost(listUnsubPost) && len(httpsURLs) > 0
	}

	return summary
}

func parseHeaderBlock(raw []byte) textproto.MIMEHeader {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return textproto.MIMEHeader{}
	}
	var buf bytes.Buffer
	buf.Write(trimmed)
	buf.WriteString("\r\n\r\n")
	tp := textproto.NewReader(bufio.NewReader(&buf))
	h, err := tp.ReadMIMEHeader()
	if err != nil && h == nil {
		return textproto.MIMEHeader{}
	}
	return h
}

func formatIMAPAddresses(addrs []imap.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if s := formatIMAPAddress(a); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

func formatIMAPAddress(a imap.Address) string {
	addr := a.Addr()
	if a.Name != "" && addr != "" {
		return fmt.Sprintf("%s <%s>", a.Name, addr)
	}
	if addr != "" {
		return addr
	}
	return a.Name
}

// GetMessage fetches a single message by UID. When MarkAsRead is false, it uses BODY.PEEK[]
// and a read-only SELECT so the message is never implicitly marked \Seen.
func (s *Service) GetMessage(ctx context.Context, req GetMessageRequest) (*MessageDetail, error) {
	if req.UID == 0 {
		return nil, fmt.Errorf("uid must be greater than 0")
	}
	if req.MarkAsRead && s.cfg.ReadOnly {
		return nil, fmt.Errorf("cannot mark message as read: %w", ErrReadOnly)
	}

	var detail *MessageDetail
	err := s.withIMAP(ctx, func(c *imapclient.Client) error {
		mailbox, msg, rawBody, err := fetchRawMessage(c, req.Mailbox, req.UID, req.MarkAsRead)
		if err != nil {
			return err
		}

		parsed, err := parseMIMEMessage(rawBody, req.MaxBodyChars)
		if err != nil {
			return err
		}

		flags := make([]string, 0, len(msg.Flags))
		for _, f := range msg.Flags {
			flags = append(flags, string(f))
		}
		if req.MarkAsRead && !containsFlag(msg.Flags, imap.FlagSeen) {
			flags = append(flags, string(imap.FlagSeen))
		}

		unsub := analyzeUnsubscribe(parsed.ListUnsubscribe, parsed.ListUnsubscribePost, parsed.ListID, parsed.RawHTML)

		detail = &MessageDetail{
			UID:           uint32(msg.UID),
			Mailbox:       mailbox,
			From:          parsed.From,
			To:            parsed.To,
			Cc:            parsed.Cc,
			ReplyTo:       parsed.ReplyTo,
			Subject:       parsed.Subject,
			Date:          parsed.Date,
			MessageID:     parsed.MessageID,
			InReplyTo:     parsed.InReplyTo,
			References:    parsed.References,
			Flags:         flags,
			SizeBytes:     msg.RFC822Size,
			Body:          parsed.Body,
			BodyTruncated: parsed.BodyTruncated,
			Unsubscribe:   unsub,
			Attachments:   parsed.Attachments,
		}
		if req.IncludeRawHTML {
			detail.RawHTML = parsed.RawHTML
		}
		if detail.Date == "" && !msg.InternalDate.IsZero() {
			detail.Date = msg.InternalDate.UTC().Format(time.RFC3339)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func fetchRawMessage(c *imapclient.Client, mailboxAlias string, uid uint32, markAsRead bool) (string, *imapclient.FetchMessageBuffer, []byte, error) {
	mailbox, err := resolveMailbox(c, mailboxAlias)
	if err != nil {
		return "", nil, nil, err
	}

	var selectOpts *imap.SelectOptions
	if !markAsRead {
		selectOpts = &imap.SelectOptions{ReadOnly: true}
	}
	if _, err := c.Select(mailbox, selectOpts).Wait(); err != nil {
		return "", nil, nil, fmt.Errorf("select mailbox %q: %w", mailbox, err)
	}

	bodySection := &imap.FetchItemBodySection{Peek: !markAsRead}
	uidSet := imap.UIDSetNum(imap.UID(uid))
	fetched, err := c.Fetch(uidSet, &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		InternalDate: true,
		RFC822Size:   true,
		Envelope:     true,
		BodySection:  []*imap.FetchItemBodySection{bodySection},
	}).Collect()
	if err != nil {
		return "", nil, nil, fmt.Errorf("FETCH UID %d in %q: %w", uid, mailbox, err)
	}
	if len(fetched) == 0 {
		return "", nil, nil, fmt.Errorf("message UID %d not found in %q", uid, mailbox)
	}

	msg := fetched[0]
	raw := msg.FindBodySection(bodySection)
	if len(raw) == 0 && len(msg.BodySection) > 0 {
		raw = msg.BodySection[0].Bytes
	}
	return mailbox, msg, raw, nil
}

func containsFlag(flags []imap.Flag, target imap.Flag) bool {
	for _, f := range flags {
		if f == target {
			return true
		}
	}
	return false
}

// SendMessage sends an email via iCloud SMTP STARTTLS without appending a duplicate to Sent Messages.
func (s *Service) SendMessage(ctx context.Context, req SendMessageRequest) (*SendResult, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if s.cfg.DisableSend {
		return nil, ErrSendDisabled
	}
	if len(req.To) == 0 {
		return nil, fmt.Errorf("at least one To recipient is required")
	}
	if strings.TrimSpace(req.Subject) == "" {
		return nil, fmt.Errorf("subject is required")
	}
	if strings.TrimSpace(req.Body) == "" && strings.TrimSpace(req.HTMLBody) == "" {
		return nil, fmt.Errorf("body or html_body is required")
	}

	msg, msgID, err := buildRFC5322Message(s.cfg, messageBuildParams{
		To:         req.To,
		Cc:         req.Cc,
		Bcc:        req.Bcc,
		ReplyTo:    req.ReplyTo,
		Subject:    req.Subject,
		Body:       req.Body,
		HTMLBody:   req.HTMLBody,
		InReplyTo:  req.InReplyTo,
		References: req.References,
	})
	if err != nil {
		return nil, err
	}

	if err := s.sendSMTP(ctx, msg); err != nil {
		return nil, err
	}

	return &SendResult{
		MessageID: msgID,
		From:      s.cfg.FromEmail,
		To:        req.To,
		Cc:        req.Cc,
		BccCount:  len(req.Bcc),
		Subject:   req.Subject,
		Sent:      true,
	}, nil
}

// CreateDraft builds an RFC 5322 message and APPENDs it to the Drafts mailbox with \Draft and \Seen.
func (s *Service) CreateDraft(ctx context.Context, req CreateDraftRequest) (*DraftResult, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}

	msg, msgID, err := buildRFC5322Message(s.cfg, messageBuildParams{
		To:         req.To,
		Cc:         req.Cc,
		Bcc:        req.Bcc,
		Subject:    req.Subject,
		Body:       req.Body,
		HTMLBody:   req.HTMLBody,
		InReplyTo:  req.InReplyTo,
		References: req.References,
		IsDraft:    true,
	})
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	if _, err := msg.WriteTo(&buf); err != nil {
		return nil, fmt.Errorf("serialize draft RFC 5322 message: %w", err)
	}

	var result *DraftResult
	err = s.withIMAP(ctx, func(c *imapclient.Client) error {
		draftsMailbox, err := resolveMailbox(c, "drafts")
		if err != nil {
			return err
		}

		appendCmd := c.Append(draftsMailbox, int64(buf.Len()), &imap.AppendOptions{
			Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen},
			Time:  time.Now(),
		})
		if _, err := appendCmd.Write(buf.Bytes()); err != nil {
			return fmt.Errorf("write draft payload: %w", err)
		}
		if err := appendCmd.Close(); err != nil {
			return fmt.Errorf("close draft append: %w", err)
		}
		appendData, err := appendCmd.Wait()
		if err != nil {
			return fmt.Errorf("IMAP APPEND to %q: %w", draftsMailbox, err)
		}

		var uid uint32
		if appendData != nil {
			uid = uint32(appendData.UID)
		}
		result = &DraftResult{
			Mailbox:   draftsMailbox,
			UID:       uid,
			MessageID: msgID,
			Subject:   req.Subject,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// UpdateFlags adds or removes \Seen, \Flagged, and/or \Answered flags on the specified UIDs.
func (s *Service) UpdateFlags(ctx context.Context, req UpdateFlagsRequest) error {
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	if len(req.UIDs) == 0 {
		return fmt.Errorf("at least one UID is required")
	}

	var addFlags []imap.Flag
	var delFlags []imap.Flag
	applyFlag := func(val *bool, flag imap.Flag) {
		if val == nil {
			return
		}
		if *val {
			addFlags = append(addFlags, flag)
		} else {
			delFlags = append(delFlags, flag)
		}
	}
	applyFlag(req.Seen, imap.FlagSeen)
	applyFlag(req.Flagged, imap.FlagFlagged)
	applyFlag(req.Answered, imap.FlagAnswered)

	if len(addFlags) == 0 && len(delFlags) == 0 {
		return fmt.Errorf("at least one flag (seen, flagged, or answered) must be specified")
	}

	uidSet := toUIDSet(req.UIDs)
	return s.withIMAP(ctx, func(c *imapclient.Client) error {
		mailbox, err := resolveMailbox(c, req.Mailbox)
		if err != nil {
			return err
		}
		if _, err := c.Select(mailbox, nil).Wait(); err != nil {
			return fmt.Errorf("select mailbox %q: %w", mailbox, err)
		}

		if len(addFlags) > 0 {
			if err := c.Store(uidSet, &imap.StoreFlags{
				Op:     imap.StoreFlagsAdd,
				Silent: true,
				Flags:  addFlags,
			}, nil).Close(); err != nil {
				return fmt.Errorf("add flags in %q: %w", mailbox, err)
			}
		}
		if len(delFlags) > 0 {
			if err := c.Store(uidSet, &imap.StoreFlags{
				Op:     imap.StoreFlagsDel,
				Silent: true,
				Flags:  delFlags,
			}, nil).Close(); err != nil {
				return fmt.Errorf("remove flags in %q: %w", mailbox, err)
			}
		}
		return nil
	})
}

// MoveMessage moves the specified UIDs from SourceMailbox to DestinationMailbox (resolving aliases).
func (s *Service) MoveMessage(ctx context.Context, req MoveMessageRequest) error {
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	if len(req.UIDs) == 0 {
		return fmt.Errorf("at least one UID is required")
	}
	if strings.TrimSpace(req.DestinationMailbox) == "" {
		return fmt.Errorf("destination_mailbox is required")
	}

	uidSet := toUIDSet(req.UIDs)
	return s.withIMAP(ctx, func(c *imapclient.Client) error {
		src, err := resolveMailbox(c, req.SourceMailbox)
		if err != nil {
			return err
		}
		dst, err := resolveMailbox(c, req.DestinationMailbox)
		if err != nil {
			return err
		}
		if strings.EqualFold(src, dst) {
			return nil
		}
		if _, err := c.Select(src, nil).Wait(); err != nil {
			return fmt.Errorf("select mailbox %q: %w", src, err)
		}
		return moveUIDs(c, uidSet, dst)
	})
}

func moveUIDs(c *imapclient.Client, uidSet imap.UIDSet, destMailbox string) error {
	caps := c.Caps()
	if caps.Has(imap.CapMove) || caps.Has(imap.CapIMAP4rev2) {
		if _, err := c.Move(uidSet, destMailbox).Wait(); err != nil {
			return fmt.Errorf("UID MOVE to %q: %w", destMailbox, err)
		}
		return nil
	}
	if _, err := c.Copy(uidSet, destMailbox).Wait(); err != nil {
		return fmt.Errorf("UID COPY to %q: %w", destMailbox, err)
	}
	if err := c.Store(uidSet, &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}, nil).Close(); err != nil {
		return fmt.Errorf("mark moved messages deleted: %w", err)
	}
	return expungeUIDs(c, uidSet)
}

func expungeUIDs(c *imapclient.Client, uidSet imap.UIDSet) error {
	caps := c.Caps()
	if caps.Has(imap.CapUIDPlus) || caps.Has(imap.CapIMAP4rev2) {
		if err := c.UIDExpunge(uidSet).Close(); err != nil {
			return fmt.Errorf("UID EXPUNGE: %w", err)
		}
		return nil
	}
	if err := c.Expunge().Close(); err != nil {
		return fmt.Errorf("EXPUNGE: %w", err)
	}
	return nil
}

// DeleteMessage deletes the specified UIDs (moving to Trash unless Permanent is true).
func (s *Service) DeleteMessage(ctx context.Context, req DeleteMessageRequest) error {
	_, err := s.DeleteMessageWithResult(ctx, req)
	return err
}

// DeleteMessageWithResult verifies requested UIDs, enforces optional ExpectedFrom sender scope,
// supports DryRun previews (allowed in read-only mode), and returns exact per-UID outcomes.
func (s *Service) DeleteMessageWithResult(ctx context.Context, req DeleteMessageRequest) (*DeleteResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if len(req.UIDs) == 0 {
		return nil, fmt.Errorf("at least one UID is required")
	}

	uniqueUIDs := dedupeUIDs(req.UIDs)
	expectedFrom := strings.ToLower(strings.TrimSpace(req.ExpectedFrom))

	var result *DeleteResult
	err := s.withIMAP(ctx, func(c *imapclient.Client) error {
		mailbox, err := resolveMailbox(c, req.Mailbox)
		if err != nil {
			return err
		}

		var destMailbox string
		if !req.Permanent {
			trashMailbox, err := resolveMailbox(c, "trash")
			if err != nil {
				return err
			}
			destMailbox = trashMailbox
		}

		selectOpts := (*imap.SelectOptions)(nil)
		if req.DryRun {
			selectOpts = &imap.SelectOptions{ReadOnly: true}
		}
		if _, err := c.Select(mailbox, selectOpts).Wait(); err != nil {
			return fmt.Errorf("select mailbox %q: %w", mailbox, err)
		}

		envelopes, err := fetchEnvelopesChunked(c, uniqueUIDs)
		if err != nil {
			return fmt.Errorf("inspect UIDs in %q: %w", mailbox, err)
		}

		toDelete := make([]uint32, 0, len(uniqueUIDs))
		missing := []uint32{}
		skipped := []uint32{}
		senderCounts := make(map[string]int)

		for _, u := range uniqueUIDs {
			env, ok := envelopes[u]
			if !ok {
				missing = append(missing, u)
				continue
			}
			fromStr := envelopeFrom(env)
			if expectedFrom != "" && !strings.Contains(strings.ToLower(fromStr), expectedFrom) {
				skipped = append(skipped, u)
				continue
			}
			toDelete = append(toDelete, u)
			if fromStr != "" {
				senderCounts[fromStr]++
			}
		}

		res := &DeleteResult{
			Mailbox:     mailbox,
			Destination: destMailbox,
			Permanent:   req.Permanent,
			DryRun:      req.DryRun,
			Requested:   len(uniqueUIDs),
			MissingUIDs: missing,
			SkippedUIDs: skipped,
		}

		if req.DryRun {
			res.DeletedUIDs = toDelete
			res.DeletedCount = len(toDelete)
			res.Senders = topSenderCounts(senderCounts, 25)
			result = res
			return nil
		}

		if len(toDelete) == 0 {
			result = res
			return nil
		}

		if !req.Permanent {
			if !strings.EqualFold(mailbox, destMailbox) {
				for _, chunk := range chunkUIDs(toDelete, imapBatchSize) {
					if err := moveUIDs(c, toUIDSet(chunk), destMailbox); err != nil {
						return err
					}
				}
			}
		} else {
			for _, chunk := range chunkUIDs(toDelete, imapBatchSize) {
				uidSet := toUIDSet(chunk)
				if err := c.Store(uidSet, &imap.StoreFlags{
					Op:     imap.StoreFlagsAdd,
					Silent: true,
					Flags:  []imap.Flag{imap.FlagDeleted},
				}, nil).Close(); err != nil {
					return fmt.Errorf("mark messages deleted in %q: %w", mailbox, err)
				}
				if err := expungeUIDs(c, uidSet); err != nil {
					return err
				}
			}
		}

		res.DeletedUIDs = toDelete
		res.DeletedCount = len(toDelete)
		result = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Unsubscribe executes the 3-tier newsletter unsubscribe workflow (RFC 8058 One-Click POST,
// RFC 2369 mailto:, and manual web-link fallback without blind HTTP GET).
// DryRun is permitted even when ICLOUD_READ_ONLY is enabled.
func (s *Service) Unsubscribe(ctx context.Context, req UnsubscribeRequest) (*UnsubscribeResult, error) {
	if req.UID == 0 {
		return nil, fmt.Errorf("uid must be greater than 0")
	}
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}

	var (
		resolvedMailbox string
		parsed          *parsedMessage
	)
	err := s.withIMAP(ctx, func(c *imapclient.Client) error {
		mb, _, rawBody, fetchErr := fetchRawMessage(c, req.Mailbox, req.UID, false)
		if fetchErr != nil {
			return fetchErr
		}
		resolvedMailbox = mb
		var parseErr error
		parsed, parseErr = parseMIMEMessage(rawBody, DefaultMaxBodyChars)
		return parseErr
	})
	if err != nil {
		return nil, err
	}

	info := analyzeUnsubscribe(parsed.ListUnsubscribe, parsed.ListUnsubscribePost, parsed.ListID, parsed.RawHTML)
	res := &UnsubscribeResult{
		From:    parsed.From,
		Subject: parsed.Subject,
	}

	if !info.CanUnsubscribe {
		res.Status = "not_found"
		res.Method = "none"
		res.Detail = "no List-Unsubscribe header or unsubscribe link found in message"
		return res, nil
	}

	if req.DryRun {
		res.Status = "dry_run"
		res.Method = info.Method
		switch info.Method {
		case "one_click_post":
			res.Target = info.OneClickURL
			res.UnsubscribeURL = info.OneClickURL
		case "mailto":
			if to, _, _, err := parseMailtoURI(info.Mailto); err == nil {
				res.Target = to
			} else {
				res.Target = info.Mailto
			}
		case "web_link":
			res.Target = info.WebURL
			res.UnsubscribeURL = info.WebURL
		}
		return res, nil
	}

	var tier1Detail string
	// Tier 1: RFC 8058 One-Click HTTPS POST.
	if info.OneClickURL != "" {
		statusCode, postErr := s.postOneClickUnsubscribe(ctx, info.OneClickURL)
		if postErr != nil {
			if errors.Is(postErr, ErrSSRFBlocked) {
				return nil, postErr
			}
			tier1Detail = fmt.Sprintf("one-click POST failed: %v", postErr)
		} else if statusCode >= 200 && statusCode < 300 {
			res.Status = "unsubscribed"
			res.Method = "one_click_post"
			res.Target = info.OneClickURL
			res.UnsubscribeURL = info.OneClickURL
			res.Detail = fmt.Sprintf("HTTP %d", statusCode)
		} else {
			tier1Detail = fmt.Sprintf("one-click POST returned HTTP %d", statusCode)
		}
	}

	// Tier 2: RFC 2369 mailto: fallback via SMTP.
	if res.Status == "" && info.Mailto != "" {
		if s.cfg.DisableSend {
			return nil, fmt.Errorf("cannot execute mailto unsubscribe: %w", ErrSendDisabled)
		}
		to, subject, body, parseErr := parseMailtoURI(info.Mailto)
		if parseErr != nil {
			return nil, parseErr
		}
		msg, _, buildErr := buildRFC5322Message(s.cfg, messageBuildParams{
			To:      []string{to},
			Subject: subject,
			Body:    body,
		})
		if buildErr != nil {
			return nil, buildErr
		}
		if sendErr := s.sendSMTP(ctx, msg); sendErr != nil {
			return nil, fmt.Errorf("mailto unsubscribe send failed: %w", sendErr)
		}
		res.Status = "unsubscribed"
		res.Method = "mailto"
		res.Target = to
		if tier1Detail != "" {
			res.Detail = tier1Detail + "; fell back to mailto"
		}
	}

	// Tier 3: Manual web-link fallback (NEVER blind-GET!).
	if res.Status == "" && info.WebURL != "" {
		res.Status = "manual_action_required"
		res.Method = "web_link"
		res.Target = info.WebURL
		res.UnsubscribeURL = info.WebURL
		if tier1Detail != "" {
			res.Detail = tier1Detail + "; manual confirmation required at unsubscribe_url"
		} else {
			res.Detail = "manual browser confirmation required; automated GET is intentionally disabled"
		}
	}

	if res.Status == "unsubscribed" && req.ArchiveAfter {
		if err := s.MoveMessage(ctx, MoveMessageRequest{
			SourceMailbox:      resolvedMailbox,
			UIDs:               []uint32{req.UID},
			DestinationMailbox: "archive",
		}); err != nil {
			return nil, fmt.Errorf("unsubscribed via %s, but archiving failed: %w", res.Method, err)
		}
		res.Archived = true
	}

	return res, nil
}

func toUIDSet(uids []uint32) imap.UIDSet {
	converted := make([]imap.UID, 0, len(uids))
	for _, u := range uids {
		converted = append(converted, imap.UID(u))
	}
	return imap.UIDSetNum(converted...)
}
