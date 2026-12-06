package contacts

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/google/uuid"
)

const (
	defaultSearchLimit = 50
	maxSearchLimit     = 200
)

// SearchContactsRequest specifies filters for searching contacts.
type SearchContactsRequest struct {
	Query           string `json:"query,omitempty"`
	AddressBookPath string `json:"address_book_path,omitempty"`
	Limit           int    `json:"limit,omitempty"`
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

// ListAddressBooks discovers and returns all CardDAV address books for the account.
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
		return out, nil
	})
}

// SearchContacts searches the specified address book (or all address books when omitted)
// using case-insensitive and phone-digit-normalized matching across FN, N, EMAIL, TEL,
// ORG, NICKNAME, and NOTE. Results are sorted deterministically by FullName and capped by Limit.
func (s *Service) SearchContacts(ctx context.Context, req SearchContactsRequest) ([]ContactSummary, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) ([]ContactSummary, error) {
		bookPaths, err := targetAddressBookPaths(rctx, sess, req.AddressBookPath)
		if err != nil {
			return nil, err
		}

		query := &carddav.AddressBookQuery{
			DataRequest: carddav.AddressDataRequest{AllProp: true},
		}

		results := make([]ContactSummary, 0)
		for _, bookPath := range bookPaths {
			objs, err := sess.client.QueryAddressBook(rctx, bookPath, query)
			if err != nil {
				return nil, fmt.Errorf("contacts: query address book %q: %w", bookPath, err)
			}
			for _, obj := range objs {
				if !matchesContactQuery(obj.Card, req.Query) {
					continue
				}
				results = append(results, cardToSummary(obj.Path, obj.Card))
			}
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

		if len(results) > limit {
			results = results[:limit]
		}
		return results, nil
	})
}

// GetContact retrieves full contact details by direct ContactPath or by UID lookup.
func (s *Service) GetContact(ctx context.Context, req GetContactRequest) (*ContactDetail, error) {
	contactPath := strings.TrimSpace(req.ContactPath)
	uid := strings.TrimSpace(req.UID)
	if contactPath == "" && uid == "" {
		return nil, fmt.Errorf("contacts: either contact_path or uid is required")
	}

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
		if contactPath != "" {
			obj, err := s.getAddressObjectWithRetry(rctx, sess, contactPath)
			if err != nil {
				return nil, fmt.Errorf("contacts: get contact %q: %w", contactPath, err)
			}
			p := obj.Path
			if p == "" {
				p = contactPath
			}
			return cardToDetail(p, obj.ETag, obj.Card), nil
		}

		bookPaths, err := targetAddressBookPaths(rctx, sess, req.AddressBookPath)
		if err != nil {
			return nil, err
		}
		query := &carddav.AddressBookQuery{
			DataRequest: carddav.AddressDataRequest{AllProp: true},
		}
		for _, bookPath := range bookPaths {
			objs, err := sess.client.QueryAddressBook(rctx, bookPath, query)
			if err != nil {
				return nil, fmt.Errorf("contacts: query address book %q for UID %q: %w", bookPath, uid, err)
			}
			for _, obj := range objs {
				if strings.EqualFold(strings.TrimSpace(obj.Card.Value(vcard.FieldUID)), uid) {
					return cardToDetail(obj.Path, obj.ETag, obj.Card), nil
				}
			}
		}
		return nil, fmt.Errorf("contacts: contact with UID %q not found", uid)
	})
}

// CreateContact creates a new vCard 3.0 contact in the specified (or default/first) address book.
func (s *Service) CreateContact(ctx context.Context, req CreateContactRequest) (*ContactDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	if strings.TrimSpace(req.FullName) == "" &&
		strings.TrimSpace(req.GivenName) == "" &&
		strings.TrimSpace(req.FamilyName) == "" &&
		strings.TrimSpace(req.Organization) == "" &&
		firstLabeledValue(req.Emails) == "" &&
		firstLabeledValue(req.Phones) == "" {
		return nil, fmt.Errorf("contacts: at least one of full_name, given_name, family_name, organization, emails, or phones is required")
	}

	uid := uuid.NewString()
	card := buildNewVCard(uid, req, time.Now().UTC())

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
		bookPath := strings.TrimSpace(req.AddressBookPath)
		if bookPath == "" {
			books, err := sess.client.FindAddressBooks(rctx, sess.homeSetPath)
			if err != nil {
				return nil, fmt.Errorf("contacts: find default address book: %w", err)
			}
			if len(books) == 0 {
				return nil, fmt.Errorf("contacts: no address books found")
			}
			for _, b := range books {
				if !b.ReadOnly {
					bookPath = b.Path
					break
				}
			}
			if bookPath == "" {
				bookPath = books[0].Path
			}
		}

		contactPath := joinDAVPath(bookPath, uid+".vcf")
		saved, err := sess.client.PutAddressObject(rctx, contactPath, card, nil)
		if err != nil {
			return nil, fmt.Errorf("contacts: put contact %q: %w", contactPath, err)
		}

		var etag string
		if saved != nil {
			etag = saved.ETag
			if saved.Path != "" {
				contactPath = saved.Path
			}
		}
		return cardToDetail(contactPath, etag, card), nil
	})
}

// UpdateContact performs a non-destructive fetch-patch-put update on an existing contact.
func (s *Service) UpdateContact(ctx context.Context, req UpdateContactRequest) (*ContactDetail, error) {
	if s.cfg.ReadOnly {
		return nil, ErrReadOnly
	}
	contactPath := strings.TrimSpace(req.ContactPath)
	if contactPath == "" {
		return nil, fmt.Errorf("contacts: contact_path is required")
	}

	return withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (*ContactDetail, error) {
		existing, err := s.getAddressObjectWithRetry(rctx, sess, contactPath)
		if err != nil {
			return nil, fmt.Errorf("contacts: fetch contact %q for update: %w", contactPath, err)
		}
		if existing.Card == nil {
			existing.Card = make(vcard.Card)
		}

		patchVCard(existing.Card, req, time.Now().UTC())

		saved, err := sess.client.PutAddressObject(rctx, contactPath, existing.Card, nil)
		if err != nil {
			return nil, fmt.Errorf("contacts: save updated contact %q: %w", contactPath, err)
		}

		etag := existing.ETag
		if saved != nil && saved.ETag != "" {
			etag = saved.ETag
		}
		return cardToDetail(contactPath, etag, existing.Card), nil
	})
}

// DeleteContact removes a contact resource at contactPath.
func (s *Service) DeleteContact(ctx context.Context, contactPath string) error {
	if s.cfg.ReadOnly {
		return ErrReadOnly
	}
	contactPath = strings.TrimSpace(contactPath)
	if contactPath == "" {
		return fmt.Errorf("contacts: contact_path is required")
	}

	_, err := withSession(ctx, s, func(rctx context.Context, sess *cardDAVSession) (struct{}, error) {
		if err := sess.client.RemoveAll(rctx, contactPath, nil); err != nil {
			return struct{}{}, fmt.Errorf("contacts: delete contact %q: %w", contactPath, err)
		}
		return struct{}{}, nil
	})
	return err
}

func targetAddressBookPaths(ctx context.Context, sess *cardDAVSession, explicitPath string) ([]string, error) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		return []string{p}, nil
	}
	books, err := sess.client.FindAddressBooks(ctx, sess.homeSetPath)
	if err != nil {
		return nil, fmt.Errorf("contacts: find address books: %w", err)
	}
	paths := make([]string, 0, len(books))
	for _, b := range books {
		paths = append(paths, b.Path)
	}
	return paths, nil
}

func joinDAVPath(base, elem string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(elem, "/")
}
