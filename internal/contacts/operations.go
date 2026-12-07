package contacts

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/google/uuid"
)

const (
	defaultSearchLimit        = 50
	maxSearchLimit            = 200
	maxAddressBookConcurrency = 4
)

var searchAddressDataProps = []string{
	vcard.FieldVersion,
	vcard.FieldUID,
	vcard.FieldFormattedName,
	vcard.FieldName,
	vcard.FieldNickname,
	vcard.FieldOrganization,
	vcard.FieldTitle,
	vcard.FieldEmail,
	vcard.FieldTelephone,
	vcard.FieldAddress,
	vcard.FieldURL,
	vcard.FieldNote,
	vcard.FieldCategories,
	vcard.FieldKind,
	fieldAppleABLabel,
	fieldAppleShowAs,
	fieldAppleKind,
}

// SearchContactsRequest specifies filters and pagination for searching contacts.
type SearchContactsRequest struct {
	Query           string `json:"query,omitempty"`
	AddressBookPath string `json:"address_book_path,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Offset          int    `json:"offset,omitempty"`
	IncludeGroups   bool   `json:"include_groups,omitempty"`
}

// GetContactRequest identifies a contact by its CardDAV path or UID.
type GetContactRequest struct {
	ContactPath     string `json:"contact_path,omitempty"`
	AddressBookPath string `json:"address_book_path,omitempty"`
	UID             string `json:"uid,omitempty"`
}

// CreateContactRequest specifies fields for creating a new vCard 3.0 contact.
type CreateContactRequest struct {
	AddressBookPath string          `json:"address_book_path,omitempty"`
	GivenName       string          `json:"given_name,omitempty"`
	FamilyName      string          `json:"family_name,omitempty"`
	MiddleName      string          `json:"middle_name,omitempty"`
	Prefix          string          `json:"prefix,omitempty"`
	Suffix          string          `json:"suffix,omitempty"`
	FullName        string          `json:"full_name,omitempty"`
	Nickname        string          `json:"nickname,omitempty"`
	Organization    string          `json:"organization,omitempty"`
	Title           string          `json:"title,omitempty"`
	Emails          []LabeledValue  `json:"emails,omitempty"`
	Phones          []LabeledValue  `json:"phones,omitempty"`
	Addresses       []PostalAddress `json:"addresses,omitempty"`
	Birthday        string          `json:"birthday,omitempty"`
	URLs            []string        `json:"urls,omitempty"`
	Note            string          `json:"note,omitempty"`
}

// UpdateContactRequest specifies a non-destructive partial update for an existing contact.
// Pointer fields: nil leaves the existing property unchanged; non-nil replaces it (empty clears).
// Slice fields: nil leaves the existing property unchanged; non-nil empty slice clears it.
type UpdateContactRequest struct {
	ContactPath  string          `json:"contact_path"`
	ETag         string          `json:"etag,omitempty"`
	DryRun       bool            `json:"dry_run,omitempty"`
	GivenName    *string         `json:"given_name,omitempty"`
	FamilyName   *string         `json:"family_name,omitempty"`
	MiddleName   *string         `json:"middle_name,omitempty"`
	Prefix       *string         `json:"prefix,omitempty"`
	Suffix       *string         `json:"suffix,omitempty"`
	FullName     *string         `json:"full_name,omitempty"`
	Nickname     *string         `json:"nickname,omitempty"`
	Organization *string         `json:"organization,omitempty"`
	Title        *string         `json:"title,omitempty"`
	Emails       []LabeledValue  `json:"emails,omitempty"`
	Phones       []LabeledValue  `json:"phones,omitempty"`
	Addresses    []PostalAddress `json:"addresses,omitempty"`
	Birthday     *string         `json:"birthday,omitempty"`
	URLs         []string        `json:"urls,omitempty"`
	Note         *string         `json:"note,omitempty"`
}

// DeleteContactRequest configures safe deletion (or dry-run preview) of a contact resource.
type DeleteContactRequest struct {
	ContactPath     string `json:"contact_path,omitempty"`
	AddressBookPath string `json:"address_book_path,omitempty"`
	UID             string `json:"uid,omitempty"`
	ConfirmName     string `json:"confirm_name,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
	ETag            string `json:"etag,omitempty"`
}

// DeleteContactResult summarizes the outcome (or dry-run preview) of DeleteContact.
type DeleteContactResult struct {
	Deleted         bool   `json:"deleted"`
	DryRun          bool   `json:"dry_run,omitempty"`
	ContactPath     string `json:"contact_path"`
	AddressBookPath string `json:"address_book_path,omitempty"`
	UID             string `json:"uid,omitempty"`
	FullName        string `json:"full_name,omitempty"`
	ETag            string `json:"etag,omitempty"`
	IsGroup         bool   `json:"is_group,omitempty"`
}

// ListAddressBooks discovers and returns all CardDAV address books for the account,
// sorted deterministically by name then path.
func (s *Service) ListAddressBooks(ctx context.Context) ([]AddressBook, error) {
	return withSessionRetry404(ctx, s, func(rctx context.Context, sess *cardDAVSession) ([]AddressBook, error) {
		rawBooks, err := sess.client.FindAddressBooks(rctx, sess.homeSetPath)
		if err != nil {
			return nil, fmt.Errorf("contacts: find address books: %w", err)
		}
		out := make([]AddressBook, 0, len(rawBooks))
		for _, b := range rawBooks {
			name := strings.TrimSpace(b.Name)
			if name == "" {
				name = b.Path
			}
			out = append(out, AddressBook{
				Path:        b.Path,
				Name:        name,
				Description: strings.TrimSpace(b.Description),
				ReadOnly:    b.ReadOnly,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if !strings.EqualFold(out[i].Name, out[j].Name) {
				return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
			}
			return out[i].Path < out[j].Path
		})
		return out, nil
	})
}

type bookTarget struct {
	path string
	name string
}

// SearchContacts searches the specified address book (or all address books in parallel when omitted)
// using case-insensitive multi-token matching across FN, N, EMAIL, TEL, ORG, TITLE, NICKNAME,
// NOTE, ADR, URL, CATEGORIES, and X-ABLABEL, plus phone-digit-normalized matching.
// Apple Contacts group cards are excluded by default unless IncludeGroups is true.
func (s *Service) SearchContacts(ctx context.Context, req SearchContactsRequest) (*SearchContactsResult, error) {
	if req.Offset < 0 {
		return nil, fmt.Errorf("%w: offset must be >= 0", ErrValidation)
	}
	explicitPath, err := validateDAVCollectionPath(req.AddressBookPath)
	if err != nil {
		return nil, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	var targets []bookTarget
	explicitBook := explicitPath != ""
	if explicitBook {
		targets = []bookTarget{{path: explicitPath}}
	} else {
		books, listErr := s.ListAddressBooks(ctx)
		if listErr != nil {
			return nil, listErr
		}
		targets = make([]bookTarget, 0, len(books))
		for _, b := range books {
			targets = append(targets, bookTarget{path: b.Path, name: b.Name})
		}
	}

	if len(targets) == 0 {
		return &SearchContactsResult{Contacts: []ContactSummary{}}, nil
	}

	type bookOutcome struct {
		summaries []ContactSummary
		warnings  []AddressBookWarning
		err       error
	}

	outcomes := make([]bookOutcome, len(targets))
	workers := len(targets)
	if workers > maxAddressBookConcurrency {
		workers = maxAddressBookConcurrency
	}

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(idx int, bt bookTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			objs, partialWarn, qErr := s.queryAddressBookForSearch(ctx, bt.path)
			if qErr != nil {
				outcomes[idx].err = qErr
				return
			}
			if partialWarn != "" {
				outcomes[idx].warnings = append(outcomes[idx].warnings, AddressBookWarning{
					AddressBookPath: bt.path,
					AddressBookName: bt.name,
					Error:           partialWarn,
				})
			}

			local := make([]ContactSummary, 0, len(objs))
			for _, obj := range objs {
				if obj.Card == nil {
					continue
				}
				if !req.IncludeGroups && isGroupCard(obj.Card) {
					continue
				}
				if !matchesContactQuery(obj.Card, req.Query) {
					continue
				}
				local = append(local, cardToSummary(obj.Path, obj.ETag, bt.path, obj.Card))
			}
			outcomes[idx].summaries = local
		}(i, target)
	}
	wg.Wait()

	var results []ContactSummary
	var warnings []AddressBookWarning
	var firstErr error
	succeeded := 0

	for i, o := range outcomes {
		if o.err != nil {
			if firstErr == nil {
				firstErr = o.err
			}
			warnings = append(warnings, AddressBookWarning{
				AddressBookPath: targets[i].path,
				AddressBookName: targets[i].name,
				Error:           o.err.Error(),
			})
			continue
		}
		succeeded++
		results = append(results, o.summaries...)
		warnings = append(warnings, o.warnings...)
	}

	if explicitBook && firstErr != nil {
		return nil, firstErr
	}
	if succeeded == 0 && firstErr != nil {
		return nil, firstErr
	}

	sort.Slice(results, func(i, j int) bool {
		li := strings.ToLower(results[i].FullName)
		lj := strings.ToLower(results[j].FullName)
		if li != lj {
			return li < lj
		}
		if results[i].FullName != results[j].FullName {
			return results[i].FullName < results[j].FullName
		}
		if results[i].UID != results[j].UID {
			return results[i].UID < results[j].UID
		}
		return results[i].ContactPath < results[j].ContactPath
	})

	totalMatched := len(results)
	start := req.Offset
	if start > totalMatched {
		start = totalMatched
	}
	end := start + limit
	if end > totalMatched {
		end = totalMatched
	}

	page := make([]ContactSummary, end-start)
	copy(page, results[start:end])

	hasMore := end < totalMatched
	nextOffset := 0
	if hasMore {
		nextOffset = end
	}

	return &SearchContactsResult{
		Contacts:     page,
		Count:        len(page),
		TotalMatched: totalMatched,
		HasMore:      hasMore,
		NextOffset:   nextOffset,
		Warnings:     warnings,
	}, nil
}

// queryAddressBookForSearch requests search-relevant vCard properties (omitting PHOTO blobs)
// and automatically falls back to AllProp if the CardDAV server rejects scoped props.
// If go-webdav returns partial results alongside a vCard decode error for one malformed card,
// the valid contacts are preserved and a privacy-safe warning is returned.
func (s *Service) queryAddressBookForSearch(ctx context.Context, bookPath string) ([]carddav.AddressObject, string, error) {
	type queryOutcome struct {
		objs    []carddav.AddressObject
		warning string
	}

	out, err := withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (queryOutcome, error) {
		scopedQuery := &carddav.AddressBookQuery{
			DataRequest: carddav.AddressDataRequest{Props: searchAddressDataProps},
		}
		objs, qErr := sess.client.QueryAddressBook(rctx, bookPath, scopedQuery)
		if qErr != nil && len(objs) == 0 && rctx.Err() == nil && shouldFallbackToAllProp(qErr) {
			s.logDAVError(rctx, "carddav_scoped_props_fallback", sess.podHost, qErr)
			allQuery := &carddav.AddressBookQuery{
				DataRequest: carddav.AddressDataRequest{AllProp: true},
			}
			objs, qErr = sess.client.QueryAddressBook(rctx, bookPath, allQuery)
		}
		if qErr != nil {
			if len(objs) > 0 {
				s.logWarn(rctx, "carddav partial vcard decode warning",
					slog.String("event", "carddav_partial_decode_warning"),
					slog.String("error_kind", "decode_partial"),
					slog.String("pod_host", sess.podHost),
					slog.Int("valid_count", len(objs)),
				)
				return queryOutcome{
					objs:    objs,
					warning: "one or more malformed vCard entries were skipped during decode",
				}, nil
			}
			return queryOutcome{}, fmt.Errorf("contacts: query address book %q: %w", bookPath, qErr)
		}
		return queryOutcome{objs: objs}, nil
	})
	if err != nil {
		return nil, "", err
	}
	return out.objs, out.warning, nil
}

func shouldFallbackToAllProp(err error) bool {
	code, ok := extractHTTPStatusCode(err)
	if !ok {
		return false
	}
	return (code >= 400 && code < 500 && code != http.StatusUnauthorized && code != http.StatusForbidden && code != http.StatusNotFound) ||
		code == http.StatusNotImplemented
}

// GetContact retrieves full contact details by direct ContactPath or by UID lookup.
func (s *Service) GetContact(ctx context.Context, req GetContactRequest) (*ContactDetail, error) {
	rawPath := strings.TrimSpace(req.ContactPath)
	uid := strings.TrimSpace(req.UID)
	if rawPath == "" && uid == "" {
		return nil, fmt.Errorf("%w: either contact_path or uid is required", ErrValidation)
	}
	bookPath, err := validateDAVCollectionPath(req.AddressBookPath)
	if err != nil {
		return nil, err
	}

	if rawPath != "" {
		contactPath, pathErr := validateDAVResourcePath(rawPath)
		if pathErr != nil {
			return nil, pathErr
		}
		return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
			obj, getErr := s.getAddressObjectWithRetry(rctx, sess, contactPath)
			if getErr != nil {
				if isNotFound(getErr) {
					return nil, fmt.Errorf("%w: %v", ErrNotFound, getErr)
				}
				return nil, fmt.Errorf("contacts: get contact %q: %w", contactPath, getErr)
			}
			p := obj.Path
			if p == "" {
				p = contactPath
			}
			return cardToDetail(p, obj.ETag, bookPath, obj.Card), nil
		})
	}

	obj, resolvedBook, err := s.findContactByUID(ctx, bookPath, uid)
	if err != nil {
		return nil, err
	}
	return cardToDetail(obj.Path, obj.ETag, resolvedBook, obj.Card), nil
}

func (s *Service) findContactByUID(ctx context.Context, explicitBookPath, uid string) (*carddav.AddressObject, string, error) {
	var bookPaths []string
	if explicitBookPath != "" {
		bookPaths = []string{explicitBookPath}
	} else {
		books, err := s.ListAddressBooks(ctx)
		if err != nil {
			return nil, "", err
		}
		bookPaths = make([]string, 0, len(books))
		for _, b := range books {
			bookPaths = append(bookPaths, b.Path)
		}
	}

	// Tier 1: Server-side CardDAV PropFilter on UID (fast 1-card response when supported).
	uidQuery := &carddav.AddressBookQuery{
		DataRequest: carddav.AddressDataRequest{AllProp: true},
		PropFilters: []carddav.PropFilter{
			{
				Name:        vcard.FieldUID,
				TextMatches: []carddav.TextMatch{{Text: uid}},
			},
		},
	}

	for _, bp := range bookPaths {
		found, err := withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*carddav.AddressObject, error) {
			objs, qErr := sess.client.QueryAddressBook(rctx, bp, uidQuery)
			if qErr != nil && len(objs) == 0 {
				// Some CardDAV servers reject or fail on PropFilter; fall through to Tier 2 scan.
				if code, ok := extractHTTPStatusCode(qErr); ok && (code == http.StatusUnauthorized || code == http.StatusForbidden) {
					return nil, fmt.Errorf("contacts: query address book %q: %w", bp, qErr)
				}
				return nil, nil
			}
			for i := range objs {
				if objs[i].Card != nil && strings.EqualFold(strings.TrimSpace(objs[i].Card.Value(vcard.FieldUID)), uid) {
					match := objs[i]
					return &match, nil
				}
			}
			return nil, nil
		})
		if err != nil {
			return nil, "", err
		}
		if found != nil {
			return found, bp, nil
		}
	}

	// Tier 2: Case-insensitive fallback scan (handles servers with case-sensitive PropFilter
	// or missing PropFilter support), followed by full GET to ensure PHOTO & ETag are intact.
	for _, bp := range bookPaths {
		objs, _, qErr := s.queryAddressBookForSearch(ctx, bp)
		if qErr != nil {
			if explicitBookPath != "" {
				return nil, "", qErr
			}
			continue
		}
		for i := range objs {
			if objs[i].Card == nil {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(objs[i].Card.Value(vcard.FieldUID)), uid) {
				matchedPath := objs[i].Path
				if matchedPath != "" {
					fullObj, getErr := withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*carddav.AddressObject, error) {
						return s.getAddressObjectWithRetry(rctx, sess, matchedPath)
					})
					if getErr == nil && fullObj != nil {
						if fullObj.Path == "" {
							fullObj.Path = matchedPath
						}
						return fullObj, bp, nil
					}
				}
				match := objs[i]
				return &match, bp, nil
			}
		}
	}

	return nil, "", fmt.Errorf("%w: no contact matched the requested UID", ErrNotFound)
}

// CreateContact creates a new vCard 3.0 contact in the specified (or default writable) address book,
// using If-None-Match: * so an existing resource is never silently overwritten.
func (s *Service) CreateContact(ctx context.Context, req CreateContactRequest) (*ContactDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}

	uid := uuid.NewString()
	card, err := buildNewVCard(uid, req, time.Now().UTC())
	if err != nil {
		return nil, err
	}

	bookPath, err := validateDAVCollectionPath(req.AddressBookPath)
	if err != nil {
		return nil, err
	}
	if bookPath == "" {
		resolved, resolveErr := s.resolveDefaultAddressBook(ctx)
		if resolveErr != nil {
			return nil, resolveErr
		}
		bookPath = resolved
	}

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
		contactPath := joinDAVPath(bookPath, uid+".vcf")
		saved, putErr := sess.client.PutAddressObject(rctx, contactPath, card, &carddav.PutAddressObjectOptions{
			IfNoneMatch: webdav.ConditionalMatch("*"),
		})
		if putErr != nil {
			if isPreconditionFailed(putErr) {
				return nil, fmt.Errorf("%w: %v", ErrConflict, putErr)
			}
			return nil, fmt.Errorf("contacts: put contact %q: %w", contactPath, putErr)
		}

		var etag string
		if saved != nil {
			etag = saved.ETag
			if saved.Path != "" {
				contactPath = saved.Path
			}
		}
		if etag == "" {
			if refreshed, refErr := s.getAddressObjectWithRetry(rctx, sess, contactPath); refErr == nil && refreshed != nil {
				etag = refreshed.ETag
			}
		}
		return cardToDetail(contactPath, etag, bookPath, card), nil
	})
}

func (s *Service) resolveDefaultAddressBook(ctx context.Context) (string, error) {
	books, err := s.ListAddressBooks(ctx)
	if err != nil {
		return "", fmt.Errorf("contacts: find default address book: %w", err)
	}
	if len(books) == 0 {
		return "", fmt.Errorf("%w: no address books found", ErrValidation)
	}
	for _, b := range books {
		if !b.ReadOnly {
			return b.Path, nil
		}
	}
	return "", fmt.Errorf("%w: no writable address books found", ErrValidation)
}

// UpdateContact performs a non-destructive fetch-patch-put update on an existing contact
// with ETag optimistic-concurrency locking (If-Match) and optional dry_run preview
// (allowed even in read-only mode).
func (s *Service) UpdateContact(ctx context.Context, req UpdateContactRequest) (*ContactDetail, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if err := validateUpdateRequest(req); err != nil {
		return nil, err
	}
	contactPath, _ := validateDAVResourcePath(req.ContactPath)

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
		existing, getErr := s.getAddressObjectWithRetry(rctx, sess, contactPath)
		if getErr != nil {
			if isNotFound(getErr) {
				return nil, fmt.Errorf("%w: %v", ErrNotFound, getErr)
			}
			return nil, fmt.Errorf("contacts: fetch contact %q for update: %w", contactPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return nil, fmt.Errorf("%w: caller ETag does not match current server version", ErrConflict)
		}
		if existing.Card == nil {
			existing.Card = make(vcard.Card)
		}

		if err := patchVCard(existing.Card, req, time.Now().UTC()); err != nil {
			return nil, err
		}

		if req.DryRun {
			preview := cardToDetail(contactPath, existing.ETag, "", existing.Card)
			preview.DryRun = true
			return preview, nil
		}

		var putOpts *carddav.PutAddressObjectOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			putOpts = &carddav.PutAddressObjectOptions{IfMatch: match}
		}
		saved, putErr := sess.client.PutAddressObject(rctx, contactPath, existing.Card, putOpts)
		if putErr != nil {
			if isPreconditionFailed(putErr) {
				return nil, fmt.Errorf("%w: %v", ErrConflict, putErr)
			}
			return nil, fmt.Errorf("contacts: save updated contact %q: %w", contactPath, putErr)
		}

		// Never fall back to pre-update existing.ETag (which is now stale).
		var etag string
		if saved != nil && saved.ETag != "" {
			etag = saved.ETag
		} else if refreshed, refErr := s.getAddressObjectWithRetry(rctx, sess, contactPath); refErr == nil && refreshed != nil {
			etag = refreshed.ETag
		}
		return cardToDetail(contactPath, etag, "", existing.Card), nil
	})
}

// DeleteContact removes a contact resource (or previews deletion when DryRun=true).
// Protects user data via:
//   - Relative resource path validation (rejects collection paths ending in "/"),
//   - dry_run preview (allowed in read-only mode),
//   - Apple Contacts group card protection (ErrGroupProtected),
//   - Explicit confirm_name verification matching the target contact's full_name (ErrConfirmationRequired),
//   - ETag / If-Match optimistic concurrency locking (ErrConflict).
func (s *Service) DeleteContact(ctx context.Context, req DeleteContactRequest) (*DeleteContactResult, error) {
	if !req.DryRun && s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}

	rawPath := strings.TrimSpace(req.ContactPath)
	uid := strings.TrimSpace(req.UID)
	if rawPath == "" && uid == "" {
		return nil, fmt.Errorf("%w: either contact_path or uid is required", ErrValidation)
	}

	bookPath, err := validateDAVCollectionPath(req.AddressBookPath)
	if err != nil {
		return nil, err
	}

	var contactPath string
	if rawPath != "" {
		validated, pathErr := validateDAVResourcePath(rawPath)
		if pathErr != nil {
			return nil, pathErr
		}
		contactPath = validated
	}

	// Hoist missing confirm_name check before any network fetch so blind deletes fail fast in 0 ms.
	if !req.DryRun && strings.TrimSpace(req.ConfirmName) == "" {
		return nil, fmt.Errorf("%w: run with dry_run=true first, confirm with the user, and pass confirm_name matching the contact's full_name", ErrConfirmationRequired)
	}

	if contactPath == "" {
		found, foundBook, findErr := s.findContactByUID(ctx, bookPath, uid)
		if findErr != nil {
			return nil, findErr
		}
		validated, pathErr := validateDAVResourcePath(found.Path)
		if pathErr != nil {
			return nil, pathErr
		}
		contactPath = validated
		if bookPath == "" {
			bookPath = foundBook
		}
	}

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*DeleteContactResult, error) {
		existing, getErr := s.getAddressObjectWithRetry(rctx, sess, contactPath)
		if getErr != nil {
			if isNotFound(getErr) {
				return nil, fmt.Errorf("%w: %v", ErrNotFound, getErr)
			}
			return nil, fmt.Errorf("contacts: fetch contact %q for delete: %w", contactPath, getErr)
		}
		if req.ETag != "" && existing.ETag != "" && !etagsEqual(req.ETag, existing.ETag) {
			return nil, fmt.Errorf("%w: caller ETag does not match current server version", ErrConflict)
		}

		detail := cardToDetail(contactPath, existing.ETag, bookPath, existing.Card)

		if req.DryRun {
			return &DeleteContactResult{
				Deleted:         false,
				DryRun:          true,
				ContactPath:     contactPath,
				AddressBookPath: detail.AddressBookPath,
				UID:             detail.UID,
				FullName:        detail.FullName,
				ETag:            existing.ETag,
				IsGroup:         detail.IsGroup,
			}, nil
		}

		if detail.IsGroup {
			return nil, fmt.Errorf("%w: use Apple Contacts to manage contact lists/groups", ErrGroupProtected)
		}

		confirm := strings.TrimSpace(req.ConfirmName)
		if confirm == "" || !strings.EqualFold(confirm, strings.TrimSpace(detail.FullName)) {
			return nil, fmt.Errorf("%w: run with dry_run=true first, confirm with the user, and pass confirm_name matching the contact's full_name", ErrConfirmationRequired)
		}

		var rmOpts *webdav.RemoveAllOptions
		if match := conditionalMatchETag(existing.ETag); match.IsSet() {
			rmOpts = &webdav.RemoveAllOptions{IfMatch: match}
		}
		if rmErr := sess.client.RemoveAll(rctx, contactPath, rmOpts); rmErr != nil {
			if isPreconditionFailed(rmErr) {
				return nil, fmt.Errorf("%w: %v", ErrConflict, rmErr)
			}
			if isNotFound(rmErr) {
				return nil, fmt.Errorf("%w: %v", ErrNotFound, rmErr)
			}
			return nil, fmt.Errorf("contacts: delete contact %q: %w", contactPath, rmErr)
		}

		return &DeleteContactResult{
			Deleted:         true,
			ContactPath:     contactPath,
			AddressBookPath: detail.AddressBookPath,
			UID:             detail.UID,
			FullName:        detail.FullName,
			ETag:            existing.ETag,
			IsGroup:         detail.IsGroup,
		}, nil
	})
}

func joinDAVPath(base, elem string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(elem, "/")
}
