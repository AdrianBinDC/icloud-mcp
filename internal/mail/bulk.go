package mail

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	imapBatchSize          = 200
	defaultBulkMaxMessages = 500
	maxBulkMessages        = 2000
	maxTopSenders          = 25
	maxSampleSubjects      = 5
	maxSampleSubjectRunes  = 80
)

// SenderCount aggregates matched messages by unique From header value.
type SenderCount struct {
	From  string `json:"from"`
	Count int    `json:"count"`
}

// BulkFilterRequest configures server-side filter-based bulk delete or move operations.
type BulkFilterRequest struct {
	Mailbox            string   `json:"mailbox,omitempty"`
	Query              string   `json:"query,omitempty"`
	From               string   `json:"from,omitempty"`
	To                 string   `json:"to,omitempty"`
	Subject            string   `json:"subject,omitempty"`
	Since              string   `json:"since,omitempty"`
	Before             string   `json:"before,omitempty"`
	UnreadOnly         bool     `json:"unread_only,omitempty"`
	FlaggedOnly        bool     `json:"flagged_only,omitempty"`
	NewslettersOnly    bool     `json:"newsletters_only,omitempty"`
	ExcludeFrom        []string `json:"exclude_from,omitempty"`
	DestinationMailbox string   `json:"destination_mailbox,omitempty"`
	Permanent          bool     `json:"permanent,omitempty"`
	DryRun             bool     `json:"dry_run"`
	MaxMessages        int      `json:"max_messages,omitempty"`
}

// BulkActionResult is the compact summary returned by DeleteByFilter and MoveByFilter.
type BulkActionResult struct {
	Action         string        `json:"action"`
	Mailbox        string        `json:"mailbox"`
	Destination    string        `json:"destination,omitempty"`
	Permanent      bool          `json:"permanent,omitempty"`
	DryRun         bool          `json:"dry_run,omitempty"`
	TotalMatched   int           `json:"total_matched"`
	ExcludedCount  int           `json:"excluded_count,omitempty"`
	AffectedCount  int           `json:"affected_count"`
	Truncated      bool          `json:"truncated,omitempty"`
	Senders        []SenderCount `json:"senders,omitempty"`
	SampleSubjects []string      `json:"sample_subjects,omitempty"`
}

// DeleteByFilter searches matching messages server-side and either previews grouped sender
// counts (DryRun=true, allowed in read-only mode) or deletes them directly on iCloud without
// passing UID lists through LLM context.
func (s *Service) DeleteByFilter(ctx context.Context, req BulkFilterRequest) (*BulkActionResult, error) {
	return s.bulkByFilter(ctx, "delete", req)
}

// MoveByFilter searches matching messages server-side and either previews grouped sender
// counts (DryRun=true, allowed in read-only mode) or moves them to DestinationMailbox directly
// on iCloud without passing UID lists through LLM context.
func (s *Service) MoveByFilter(ctx context.Context, req BulkFilterRequest) (*BulkActionResult, error) {
	if strings.TrimSpace(req.DestinationMailbox) == "" {
		return nil, fmt.Errorf("destination_mailbox is required")
	}
	return s.bulkByFilter(ctx, "move", req)
}

func (s *Service) bulkByFilter(ctx context.Context, action string, req BulkFilterRequest) (*BulkActionResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if !hasAnyBulkFilter(req) {
		return nil, fmt.Errorf("at least one filter (from, to, subject, query, since, before, unread_only, flagged_only, or newsletters_only) is required for bulk %s", action)
	}

	maxMsgs := req.MaxMessages
	if maxMsgs <= 0 {
		maxMsgs = defaultBulkMaxMessages
	} else if maxMsgs > maxBulkMessages {
		maxMsgs = maxBulkMessages
	}

	criteria, err := buildSearchCriteria(SearchRequest{
		Mailbox:         req.Mailbox,
		Query:           req.Query,
		From:            req.From,
		To:              req.To,
		Subject:         req.Subject,
		Since:           req.Since,
		Before:          req.Before,
		UnreadOnly:      req.UnreadOnly,
		FlaggedOnly:     req.FlaggedOnly,
		NewslettersOnly: req.NewslettersOnly,
	})
	if err != nil {
		return nil, err
	}

	excludeLower := make([]string, 0, len(req.ExcludeFrom))
	for _, ex := range req.ExcludeFrom {
		if trimmed := strings.ToLower(strings.TrimSpace(ex)); trimmed != "" {
			excludeLower = append(excludeLower, trimmed)
		}
	}

	var result *BulkActionResult
	err = s.withIMAP(ctx, func(c *imapclient.Client) error {
		mailbox, err := resolveMailbox(c, req.Mailbox)
		if err != nil {
			return err
		}

		var destMailbox string
		switch action {
		case "move":
			destMailbox, err = resolveMailbox(c, req.DestinationMailbox)
			if err != nil {
				return err
			}
		case "delete":
			if !req.Permanent {
				destMailbox, err = resolveMailbox(c, "trash")
				if err != nil {
					return err
				}
			}
		}

		selectOpts := (*imap.SelectOptions)(nil)
		if req.DryRun {
			selectOpts = &imap.SelectOptions{ReadOnly: true}
		}
		if _, err := c.Select(mailbox, selectOpts).Wait(); err != nil {
			return fmt.Errorf("select mailbox %q: %w", mailbox, err)
		}

		searchData, err := c.UIDSearch(criteria, nil).Wait()
		if err != nil {
			return fmt.Errorf("UID SEARCH in %q: %w", mailbox, err)
		}

		rawUIDs := searchData.AllUIDs()
		sort.Slice(rawUIDs, func(i, j int) bool {
			return rawUIDs[i] > rawUIDs[j]
		})

		res := &BulkActionResult{
			Action:      action,
			Mailbox:     mailbox,
			Destination: destMailbox,
			Permanent:   action == "delete" && req.Permanent,
			DryRun:      req.DryRun,
		}

		if len(rawUIDs) == 0 {
			result = res
			return nil
		}

		allUIDs := make([]uint32, len(rawUIDs))
		for i, u := range rawUIDs {
			allUIDs[i] = uint32(u)
		}

		// Inspect envelopes when dry_run or exclude_from is used so we can return an exact
		// sender breakdown (catching 2FA/transactional addresses) and filter out exclusions.
		// When newsletters_only is enabled, also peek List-Unsubscribe / List-ID headers
		// client-side because iCloud IMAP rejects UID SEARCH HEADER on those fields.
		targetUIDs := allUIDs
		needEnvelopes := req.DryRun || len(excludeLower) > 0
		if needEnvelopes || req.NewslettersOnly {
			metaByUID, err := fetchBulkMetadataChunked(ctx, c, allUIDs, needEnvelopes, req.NewslettersOnly)
			if err != nil {
				return fmt.Errorf("fetch message metadata in %q: %w", mailbox, err)
			}

			senderCounts := make(map[string]int)
			sampleSeen := make(map[string]struct{})
			samples := make([]string, 0, maxSampleSubjects)
			filtered := make([]uint32, 0, len(allUIDs))

			for _, u := range allUIDs {
				meta, ok := metaByUID[u]
				if !ok {
					continue
				}
				if req.NewslettersOnly && !meta.isNewsletter {
					continue
				}
				if needEnvelopes {
					fromStr := envelopeFrom(meta.envelope)
					if matchesAnySubstring(fromStr, excludeLower) {
						res.ExcludedCount++
						continue
					}
					if fromStr != "" {
						senderCounts[fromStr]++
					}
					if len(samples) < maxSampleSubjects && meta.envelope != nil {
						subj := truncateRunes(strings.TrimSpace(meta.envelope.Subject), maxSampleSubjectRunes)
						if subj != "" {
							if _, dup := sampleSeen[subj]; !dup {
								sampleSeen[subj] = struct{}{}
								samples = append(samples, subj)
							}
						}
					}
				}
				filtered = append(filtered, u)
			}
			targetUIDs = filtered
			if needEnvelopes {
				res.Senders = topSenderCounts(senderCounts, maxTopSenders)
				res.SampleSubjects = samples
			}
		}

		res.TotalMatched = len(targetUIDs)
		if req.DryRun || len(targetUIDs) == 0 {
			result = res
			return nil
		}

		if len(targetUIDs) > maxMsgs {
			targetUIDs = targetUIDs[:maxMsgs]
			res.Truncated = true
		}

		if action == "delete" && req.Permanent {
			for _, chunk := range chunkUIDs(targetUIDs, imapBatchSize) {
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
		} else if !strings.EqualFold(mailbox, destMailbox) {
			for _, chunk := range chunkUIDs(targetUIDs, imapBatchSize) {
				if err := moveUIDs(c, toUIDSet(chunk), destMailbox); err != nil {
					return err
				}
			}
		}

		res.AffectedCount = len(targetUIDs)
		result = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func hasAnyBulkFilter(req BulkFilterRequest) bool {
	return strings.TrimSpace(req.Query) != "" ||
		strings.TrimSpace(req.From) != "" ||
		strings.TrimSpace(req.To) != "" ||
		strings.TrimSpace(req.Subject) != "" ||
		strings.TrimSpace(req.Since) != "" ||
		strings.TrimSpace(req.Before) != "" ||
		req.UnreadOnly ||
		req.FlaggedOnly ||
		req.NewslettersOnly
}

type bulkMessageMeta struct {
	envelope     *imap.Envelope
	isNewsletter bool
}

func fetchBulkMetadataChunked(
	ctx context.Context,
	c *imapclient.Client,
	uids []uint32,
	includeEnvelope bool,
	includeNewsletter bool,
) (map[uint32]bulkMessageMeta, error) {
	out := make(map[uint32]bulkMessageMeta, len(uids))
	fetchOpts := &imap.FetchOptions{
		UID:      true,
		Envelope: includeEnvelope,
	}
	var headerSection *imap.FetchItemBodySection
	if includeNewsletter {
		headerSection = newsletterHeaderSection()
		fetchOpts.BodySection = []*imap.FetchItemBodySection{headerSection}
	}

	for _, chunk := range chunkUIDs(uids, imapBatchSize) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fetched, err := c.Fetch(toUIDSet(chunk), fetchOpts).Collect()
		if err != nil {
			return nil, err
		}
		for _, msg := range fetched {
			meta := bulkMessageMeta{
				envelope: msg.Envelope,
			}
			if includeNewsletter {
				meta.isNewsletter = hasNewsletterHeaders(extractHeaderBytes(msg, headerSection))
			}
			out[uint32(msg.UID)] = meta
		}
	}
	return out, nil
}

func fetchEnvelopesChunked(c *imapclient.Client, uids []uint32) (map[uint32]*imap.Envelope, error) {
	out := make(map[uint32]*imap.Envelope, len(uids))
	for _, chunk := range chunkUIDs(uids, imapBatchSize) {
		fetched, err := c.Fetch(toUIDSet(chunk), &imap.FetchOptions{
			UID:      true,
			Envelope: true,
		}).Collect()
		if err != nil {
			return nil, err
		}
		for _, msg := range fetched {
			out[uint32(msg.UID)] = msg.Envelope
		}
	}
	return out, nil
}

func envelopeFrom(env *imap.Envelope) string {
	if env == nil || len(env.From) == 0 {
		return ""
	}
	return formatIMAPAddresses(env.From)
}

func matchesAnySubstring(value string, lowerNeedles []string) bool {
	if len(lowerNeedles) == 0 {
		return false
	}
	lv := strings.ToLower(value)
	for _, n := range lowerNeedles {
		if strings.Contains(lv, n) {
			return true
		}
	}
	return false
}

func dedupeUIDs(uids []uint32) []uint32 {
	seen := make(map[uint32]struct{}, len(uids))
	out := make([]uint32, 0, len(uids))
	for _, u := range uids {
		if u == 0 {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func chunkUIDs(uids []uint32, size int) [][]uint32 {
	if size <= 0 || len(uids) == 0 {
		return nil
	}
	chunks := make([][]uint32, 0, (len(uids)+size-1)/size)
	for i := 0; i < len(uids); i += size {
		end := i + size
		if end > len(uids) {
			end = len(uids)
		}
		chunks = append(chunks, uids[i:end])
	}
	return chunks
}

func topSenderCounts(counts map[string]int, maxN int) []SenderCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]SenderCount, 0, len(counts))
	for from, n := range counts {
		out = append(out, SenderCount{From: from, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].From < out[j].From
	})
	if maxN > 0 && len(out) > maxN {
		out = out[:maxN]
	}
	return out
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}
