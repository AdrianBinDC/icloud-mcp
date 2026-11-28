package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/html"
)

// ErrSSRFBlocked is returned when an unsubscribe URL resolves to a forbidden non-public IP or scheme.
var ErrSSRFBlocked = errors.New("SSRF protection blocked unsubscribe request")

// UnsubscribeInfo summarizes unsubscribe capabilities detected on a message.
type UnsubscribeInfo struct {
	CanUnsubscribe bool   `json:"can_unsubscribe"`
	Method         string `json:"method"` // "one_click_post" | "mailto" | "web_link" | "none"
	ListID         string `json:"list_id,omitempty"`
	WebURL         string `json:"web_url,omitempty"`
	Mailto         string `json:"mailto,omitempty"`
	OneClickURL    string `json:"one_click_url,omitempty"`
}

// UnsubscribeRequest specifies arguments for the mail_unsubscribe workflow.
type UnsubscribeRequest struct {
	Mailbox      string `json:"mailbox,omitempty"`
	UID          uint32 `json:"uid"`
	DryRun       bool   `json:"dry_run,omitempty"`
	ArchiveAfter bool   `json:"archive_after,omitempty"`
}

// UnsubscribeResult describes the outcome of the 3-tier unsubscribe workflow.
type UnsubscribeResult struct {
	Status         string `json:"status"` // "unsubscribed" | "dry_run" | "manual_action_required" | "not_found"
	Method         string `json:"method"` // "one_click_post" | "mailto" | "web_link" | "none"
	Target         string `json:"target,omitempty"`
	UnsubscribeURL string `json:"unsubscribe_url,omitempty"`
	From           string `json:"from,omitempty"`
	Subject        string `json:"subject,omitempty"`
	Archived       bool   `json:"archived"`
	Detail         string `json:"detail,omitempty"`
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// parseListUnsubscribeHeader extracts <...> URI tokens per RFC 2369 without splitting
// on commas that appear inside angle-bracketed URLs.
func parseListUnsubscribeHeader(headerVal string) (httpsURLs []string, mailtoURIs []string) {
	s := headerVal
	for {
		start := strings.IndexByte(s, '<')
		if start == -1 {
			break
		}
		rest := s[start+1:]
		end := strings.IndexByte(rest, '>')
		if end == -1 {
			break
		}
		token := strings.TrimSpace(rest[:end])
		s = rest[end+1:]

		if token == "" {
			continue
		}
		u, err := url.Parse(token)
		if err != nil {
			continue
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			if u.Host != "" {
				httpsURLs = append(httpsURLs, token)
			}
		case "mailto":
			mailtoURIs = append(mailtoURIs, token)
		}
	}
	return httpsURLs, mailtoURIs
}

// hasOneClickPost reports whether List-Unsubscribe-Post indicates RFC 8058 One-Click support.
func hasOneClickPost(headerVal string) bool {
	if strings.TrimSpace(headerVal) == "" {
		return false
	}
	parts := strings.FieldsFunc(headerVal, func(r rune) bool {
		return r == ';' || r == ','
	})
	for _, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.ToLower(strings.TrimSpace(kv[1]))
		if k == "list-unsubscribe" && v == "one-click" {
			return true
		}
	}
	return false
}

// extractHTMLUnsubscribeLinks scans <a href="https://..."> anchors in HTML for unsubscribe /
// opt-out / preferences links without fetching any of them.
func extractHTMLUnsubscribeLinks(rawHTML string) []string {
	if strings.TrimSpace(rawHTML) == "" {
		return nil
	}

	tokenizer := html.NewTokenizer(strings.NewReader(rawHTML))
	var (
		inAnchor    bool
		currentHref string
		anchorText  strings.Builder
		primary     []string
		secondary   []string
		seen        = make(map[string]struct{})
	)

	record := func(href, text string) {
		href = strings.TrimSpace(href)
		if href == "" {
			return
		}
		u, err := url.Parse(href)
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
			return
		}
		if _, dup := seen[href]; dup {
			return
		}

		lowerHref := strings.ToLower(href)
		lowerText := strings.ToLower(strings.TrimSpace(text))
		combined := lowerText + " " + lowerHref

		if strings.Contains(combined, "unsubscribe") {
			seen[href] = struct{}{}
			primary = append(primary, href)
			return
		}

		secondaryKeywords := []string{
			"opt-out",
			"opt out",
			"optout",
			"manage preferences",
			"email preferences",
			"notification preferences",
			"subscription preferences",
			"remove me",
		}
		for _, kw := range secondaryKeywords {
			if strings.Contains(combined, kw) {
				seen[href] = struct{}{}
				secondary = append(secondary, href)
				return
			}
		}
	}

	for {
		tt := tokenizer.Next()
		switch tt {
		case html.ErrorToken:
			return append(primary, secondary...)
		case html.StartTagToken:
			tn, hasAttr := tokenizer.TagName()
			if strings.EqualFold(string(tn), "a") {
				inAnchor = true
				currentHref = ""
				anchorText.Reset()
				for hasAttr {
					k, v, more := tokenizer.TagAttr()
					if strings.EqualFold(string(k), "href") {
						currentHref = string(v)
					}
					hasAttr = more
				}
			}
		case html.TextToken:
			if inAnchor {
				anchorText.Write(tokenizer.Text())
			}
		case html.EndTagToken:
			tn, _ := tokenizer.TagName()
			if strings.EqualFold(string(tn), "a") && inAnchor {
				record(currentHref, anchorText.String())
				inAnchor = false
				currentHref = ""
				anchorText.Reset()
			}
		}
	}
}

func analyzeUnsubscribe(listUnsub, listUnsubPost, listID, rawHTML string) UnsubscribeInfo {
	httpsURLs, mailtoURIs := parseListUnsubscribeHeader(listUnsub)
	oneClick := hasOneClickPost(listUnsubPost)

	info := UnsubscribeInfo{
		Method: "none",
		ListID: strings.TrimSpace(listID),
	}
	if len(httpsURLs) > 0 {
		info.WebURL = httpsURLs[0]
	}
	if len(mailtoURIs) > 0 {
		info.Mailto = mailtoURIs[0]
	}

	switch {
	case oneClick && len(httpsURLs) > 0:
		info.CanUnsubscribe = true
		info.Method = "one_click_post"
		info.OneClickURL = httpsURLs[0]
	case len(mailtoURIs) > 0:
		info.CanUnsubscribe = true
		info.Method = "mailto"
	case len(httpsURLs) > 0:
		info.CanUnsubscribe = true
		info.Method = "web_link"
	default:
		if links := extractHTMLUnsubscribeLinks(rawHTML); len(links) > 0 {
			info.CanUnsubscribe = true
			info.Method = "web_link"
			info.WebURL = links[0]
		}
	}

	return info
}

// parseMailtoURI extracts recipient address, subject, and body from a mailto: URI,
// defaulting empty subject and body to "Unsubscribe".
func parseMailtoURI(raw string) (to, subject, body string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", fmt.Errorf("invalid mailto URI: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "mailto") {
		return "", "", "", fmt.Errorf("expected mailto URI, got scheme %q", u.Scheme)
	}

	rawRecipient := u.Opaque
	if unescaped, uErr := url.PathUnescape(rawRecipient); uErr == nil {
		rawRecipient = unescaped
	}
	rawRecipient = strings.TrimSpace(rawRecipient)
	if rawRecipient == "" {
		return "", "", "", fmt.Errorf("mailto URI missing recipient address")
	}

	// RFC 6068 allows comma-separated recipients; take first valid address.
	firstRecipient := strings.TrimSpace(strings.Split(rawRecipient, ",")[0])
	addr, err := mail.ParseAddress(firstRecipient)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid mailto recipient %q: %w", firstRecipient, err)
	}

	q := u.Query()
	for k, vals := range q {
		if len(vals) == 0 {
			continue
		}
		switch strings.ToLower(k) {
		case "subject":
			if subject == "" {
				subject = strings.TrimSpace(vals[0])
			}
		case "body":
			if body == "" {
				body = strings.TrimSpace(vals[0])
			}
		}
	}
	if subject == "" {
		subject = "Unsubscribe"
	}
	if body == "" {
		body = "Unsubscribe"
	}

	return addr.Address, subject, body, nil
}

// validatePublicAddr rejects loopback, private, link-local, multicast, unspecified,
// CGNAT, and broadcast IP addresses to defend against SSRF.
func validatePublicAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrSSRFBlocked)
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr) ||
		addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return fmt.Errorf("%w: forbidden IP %s", ErrSSRFBlocked, addr.String())
	}
	return nil
}

// newUnsubscribeHTTPClient builds an HTTP client with a dialer-level Control hook
// enforcing SSRF IP checks on resolved addresses (defeating DNS rebinding) and HTTPS-only redirects.
func newUnsubscribeHTTPClient(allowLocalForTests bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 15 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			if allowLocalForTests {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: parse dial address %q: %v", ErrSSRFBlocked, address, err)
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%w: invalid resolved IP %q: %v", ErrSSRFBlocked, host, err)
			}
			return validatePublicAddr(ip)
		},
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("%w: redirect to non-https scheme %q", ErrSSRFBlocked, req.URL.Scheme)
			}
			return nil
		},
	}
}

func (s *Service) postOneClickUnsubscribe(ctx context.Context, rawURL string) (int, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return 0, fmt.Errorf("invalid unsubscribe URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return 0, fmt.Errorf("%w: scheme %q not allowed (https required)", ErrSSRFBlocked, u.Scheme)
	}
	if !s.allowLocalUnsubscribe {
		if ip, parseErr := netip.ParseAddr(u.Hostname()); parseErr == nil {
			if err := validatePublicAddr(ip); err != nil {
				return 0, err
			}
		}
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		u.String(),
		strings.NewReader("List-Unsubscribe=One-Click"),
	)
	if err != nil {
		return 0, fmt.Errorf("build one-click request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "icloud-mcp/1.0")

	resp, err := s.unsubHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	return resp.StatusCode, nil
}
