package mail

import (
	"bytes"
	"fmt"
	"io"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomessage_mail "github.com/emersion/go-message/mail"
	"github.com/google/uuid"
	gomail "github.com/wneessen/go-mail"
	"golang.org/x/net/html"
)

// DefaultMaxBodyChars is the default character cap applied to extracted message bodies.
const DefaultMaxBodyChars = 20000

// AttachmentInfo describes a non-body attachment on a message.
type AttachmentInfo struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

// parsedMessage holds extracted headers, body text, optional HTML, and attachment metadata.
type parsedMessage struct {
	From                string
	To                  []string
	Cc                  []string
	ReplyTo             []string
	Subject             string
	Date                string
	MessageID           string
	InReplyTo           string
	References          []string
	ListUnsubscribe     string
	ListUnsubscribePost string
	ListID              string
	Body                string
	BodyTruncated       bool
	RawHTML             string
	Attachments         []AttachmentInfo
}

// parseMIMEMessage parses a raw RFC 5322 message, preferring text/plain and falling back
// to stripped text/html, handling non-UTF8 charsets, truncating body text, and collecting
// attachment metadata and unsubscribe headers.
func parseMIMEMessage(raw []byte, maxBodyChars int) (*parsedMessage, error) {
	if maxBodyChars <= 0 {
		maxBodyChars = DefaultMaxBodyChars
	}

	mr, err := gomessage_mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("parse MIME message: %w", err)
	}
	defer func() {
		if mr != nil {
			_ = mr.Close()
		}
	}()

	pm := &parsedMessage{}

	h := mr.Header
	pm.From = formatAddressListSingle(h, "From")
	pm.To = formatAddressListSlice(h, "To")
	pm.Cc = formatAddressListSlice(h, "Cc")
	pm.ReplyTo = formatAddressListSlice(h, "Reply-To")

	if subj, err := h.Subject(); err == nil {
		pm.Subject = subj
	} else {
		pm.Subject = strings.TrimSpace(h.Get("Subject"))
	}

	if dt, err := h.Date(); err == nil && !dt.IsZero() {
		pm.Date = dt.UTC().Format(time.RFC3339)
	} else {
		pm.Date = strings.TrimSpace(h.Get("Date"))
	}

	if msgID, err := h.MessageID(); err == nil && msgID != "" {
		pm.MessageID = normalizeMessageID(msgID)
	} else if rawID := strings.TrimSpace(h.Get("Message-ID")); rawID != "" {
		pm.MessageID = normalizeMessageID(rawID)
	}

	if inReplyTo, err := h.MsgIDList("In-Reply-To"); err == nil && len(inReplyTo) > 0 {
		pm.InReplyTo = normalizeMessageID(inReplyTo[0])
	} else if rawIRT := strings.TrimSpace(h.Get("In-Reply-To")); rawIRT != "" {
		pm.InReplyTo = normalizeMessageID(rawIRT)
	}

	if refs, err := h.MsgIDList("References"); err == nil && len(refs) > 0 {
		for _, r := range refs {
			pm.References = append(pm.References, normalizeMessageID(r))
		}
	} else if rawRefs := strings.TrimSpace(h.Get("References")); rawRefs != "" {
		for _, f := range strings.Fields(rawRefs) {
			pm.References = append(pm.References, normalizeMessageID(f))
		}
	}

	pm.ListUnsubscribe = joinHeaderValues(h, "List-Unsubscribe", ", ")
	pm.ListUnsubscribePost = joinHeaderValues(h, "List-Unsubscribe-Post", "; ")
	pm.ListID = strings.TrimSpace(h.Get("List-ID"))

	var plainParts []string
	var htmlParts []string

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			if message.IsUnknownCharset(err) && part != nil {
				// Proceed with raw bytes when charset is unrecognized.
			} else {
				break
			}
		}

		switch ph := part.Header.(type) {
		case *gomessage_mail.InlineHeader:
			ct, params, _ := ph.ContentType()
			ct = strings.ToLower(strings.TrimSpace(ct))
			if ct == "" {
				ct = "text/plain"
			}
			disp, dispParams, _ := ph.ContentDisposition()
			if strings.EqualFold(disp, "attachment") {
				size, _ := io.Copy(io.Discard, part.Body)
				fname := dispParams["filename"]
				if fname == "" {
					fname = params["name"]
				}
				pm.Attachments = append(pm.Attachments, AttachmentInfo{
					Filename:    fname,
					ContentType: ct,
					SizeBytes:   size,
				})
				continue
			}

			switch {
			case ct == "text/plain":
				b, _ := io.ReadAll(part.Body)
				if len(b) > 0 {
					plainParts = append(plainParts, string(b))
				}
			case ct == "text/html":
				b, _ := io.ReadAll(part.Body)
				if len(b) > 0 {
					htmlParts = append(htmlParts, string(b))
				}
			default:
				size, _ := io.Copy(io.Discard, part.Body)
				fname := dispParams["filename"]
				if fname == "" {
					fname = params["name"]
				}
				pm.Attachments = append(pm.Attachments, AttachmentInfo{
					Filename:    fname,
					ContentType: ct,
					SizeBytes:   size,
				})
			}

		case *gomessage_mail.AttachmentHeader:
			fname, _ := ph.Filename()
			ct, params, _ := ph.ContentType()
			ct = strings.ToLower(strings.TrimSpace(ct))
			if fname == "" {
				fname = params["name"]
			}
			size, _ := io.Copy(io.Discard, part.Body)
			pm.Attachments = append(pm.Attachments, AttachmentInfo{
				Filename:    fname,
				ContentType: ct,
				SizeBytes:   size,
			})
		}
	}

	pm.RawHTML = strings.TrimSpace(strings.Join(htmlParts, "\n\n"))

	plainText := strings.TrimSpace(strings.Join(plainParts, "\n\n"))
	body := plainText
	if body == "" && pm.RawHTML != "" {
		body = htmlToText(pm.RawHTML)
	}

	pm.Body, pm.BodyTruncated = truncateBody(body, maxBodyChars)
	return pm, nil
}

func joinHeaderValues(h gomessage_mail.Header, key, sep string) string {
	var vals []string
	fields := h.FieldsByKey(key)
	for fields.Next() {
		if v := strings.TrimSpace(fields.Value()); v != "" {
			vals = append(vals, v)
		}
	}
	return strings.Join(vals, sep)
}

func formatAddressListSingle(h gomessage_mail.Header, key string) string {
	addrs := formatAddressListSlice(h, key)
	return strings.Join(addrs, ", ")
}

func formatAddressListSlice(h gomessage_mail.Header, key string) []string {
	addrs, err := h.AddressList(key)
	if err == nil && len(addrs) > 0 {
		out := make([]string, 0, len(addrs))
		for _, a := range addrs {
			if a == nil {
				continue
			}
			out = append(out, formatMailAddress(a))
		}
		return out
	}
	if raw := strings.TrimSpace(h.Get(key)); raw != "" {
		return []string{raw}
	}
	return nil
}

func formatMailAddress(a *mail.Address) string {
	if a.Name != "" {
		return fmt.Sprintf("%s <%s>", a.Name, a.Address)
	}
	return a.Address
}

func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	id = strings.TrimPrefix(id, "<")
	id = strings.TrimSuffix(id, ">")
	return "<" + id + ">"
}

// truncateBody caps body at maxChars runes and appends a [truncated ...] marker when truncated.
func truncateBody(body string, maxChars int) (string, bool) {
	if maxChars <= 0 {
		maxChars = DefaultMaxBodyChars
	}
	runes := []rune(body)
	if len(runes) <= maxChars {
		return body, false
	}
	omitted := len(runes) - maxChars
	return string(runes[:maxChars]) + fmt.Sprintf("\n\n[truncated %d chars]", omitted), true
}

// htmlToText strips HTML tags, <script>, and <style> blocks into readable plain text.
func htmlToText(rawHTML string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(rawHTML))
	var b strings.Builder
	skipDepth := 0

	isSkipTag := func(tag string) bool {
		switch tag {
		case "script", "style", "noscript", "head", "title", "template":
			return true
		default:
			return false
		}
	}

	isBlockTag := func(tag string) bool {
		switch tag {
		case "p", "div", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6",
			"blockquote", "hr", "section", "article", "header", "footer", "table", "pre":
			return true
		default:
			return false
		}
	}

	for {
		tt := tokenizer.Next()
		switch tt {
		case html.ErrorToken:
			return normalizePlainText(b.String())

		case html.StartTagToken:
			tn, _ := tokenizer.TagName()
			tag := strings.ToLower(string(tn))
			if isSkipTag(tag) {
				skipDepth++
				continue
			}
			if skipDepth == 0 {
				if isBlockTag(tag) {
					b.WriteByte('\n')
				} else if tag == "td" || tag == "th" {
					b.WriteByte(' ')
				}
			}

		case html.SelfClosingTagToken:
			if skipDepth == 0 {
				tn, _ := tokenizer.TagName()
				tag := strings.ToLower(string(tn))
				if tag == "br" || tag == "hr" {
					b.WriteByte('\n')
				}
			}

		case html.EndTagToken:
			tn, _ := tokenizer.TagName()
			tag := strings.ToLower(string(tn))
			if isSkipTag(tag) {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth == 0 && isBlockTag(tag) {
				b.WriteByte('\n')
			}

		case html.TextToken:
			if skipDepth > 0 {
				continue
			}
			text := string(tokenizer.Text())
			b.WriteString(text)
		}
	}
}

func normalizePlainText(in string) string {
	in = strings.ReplaceAll(in, "\r\n", "\n")
	in = strings.ReplaceAll(in, "\r", "\n")
	lines := strings.Split(in, "\n")

	var out []string
	blankRun := 0
	for _, line := range lines {
		cleaned := collapseInlineSpaces(line)
		if cleaned == "" {
			if len(out) == 0 {
				continue
			}
			blankRun++
			if blankRun <= 1 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, cleaned)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func collapseInlineSpaces(s string) string {
	var b strings.Builder
	inSpace := false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

type messageBuildParams struct {
	To         []string
	Cc         []string
	Bcc        []string
	ReplyTo    string
	Subject    string
	Body       string
	HTMLBody   string
	InReplyTo  string
	References []string
	IsDraft    bool
}

// buildRFC5322Message constructs a standards-compliant RFC 5322 message via wneessen/go-mail
// suitable for both SMTP sending and IMAP Draft APPEND serialization (via msg.WriteTo).
func buildRFC5322Message(cfg config.Config, params messageBuildParams) (*gomail.Msg, string, error) {
	msg := gomail.NewMsg()

	fromEmail := strings.TrimSpace(cfg.FromEmail)
	if fromEmail == "" {
		fromEmail = strings.TrimSpace(cfg.Email)
	}
	if fromEmail == "" {
		return nil, "", fmt.Errorf("missing From email address in configuration")
	}

	if strings.TrimSpace(cfg.FromName) != "" {
		if err := msg.FromFormat(strings.TrimSpace(cfg.FromName), fromEmail); err != nil {
			return nil, "", fmt.Errorf("invalid From address: %w", err)
		}
	} else {
		if err := msg.From(fromEmail); err != nil {
			return nil, "", fmt.Errorf("invalid From address: %w", err)
		}
	}

	if len(params.To) > 0 {
		if err := msg.To(params.To...); err != nil {
			return nil, "", fmt.Errorf("invalid To recipient: %w", err)
		}
	} else if !params.IsDraft {
		return nil, "", fmt.Errorf("at least one To recipient is required")
	}

	if len(params.Cc) > 0 {
		if err := msg.Cc(params.Cc...); err != nil {
			return nil, "", fmt.Errorf("invalid Cc recipient: %w", err)
		}
	}
	if len(params.Bcc) > 0 {
		if err := msg.Bcc(params.Bcc...); err != nil {
			return nil, "", fmt.Errorf("invalid Bcc recipient: %w", err)
		}
	}
	if strings.TrimSpace(params.ReplyTo) != "" {
		if err := msg.ReplyTo(strings.TrimSpace(params.ReplyTo)); err != nil {
			return nil, "", fmt.Errorf("invalid Reply-To address: %w", err)
		}
	}

	msg.Subject(params.Subject)
	msg.SetDate()

	domain := "icloud.com"
	if parts := strings.Split(fromEmail, "@"); len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
		domain = strings.TrimSpace(parts[1])
	}
	rawMsgID := fmt.Sprintf("%s@%s", uuid.NewString(), domain)
	msg.SetMessageIDWithValue(rawMsgID)

	if strings.TrimSpace(params.InReplyTo) != "" {
		msg.SetGenHeader(gomail.HeaderInReplyTo, normalizeMessageID(params.InReplyTo))
	}
	if len(params.References) > 0 {
		normalized := make([]string, 0, len(params.References))
		for _, ref := range params.References {
			if r := normalizeMessageID(ref); r != "" {
				normalized = append(normalized, r)
			}
		}
		if len(normalized) > 0 {
			msg.SetGenHeader(gomail.HeaderReferences, strings.Join(normalized, " "))
		}
	}

	switch {
	case params.Body != "" && params.HTMLBody != "":
		msg.SetBodyString(gomail.TypeTextPlain, params.Body)
		msg.AddAlternativeString(gomail.TypeTextHTML, params.HTMLBody)
	case params.HTMLBody != "":
		msg.SetBodyString(gomail.TypeTextHTML, params.HTMLBody)
	default:
		msg.SetBodyString(gomail.TypeTextPlain, params.Body)
	}

	return msg, "<" + rawMsgID + ">", nil
}
