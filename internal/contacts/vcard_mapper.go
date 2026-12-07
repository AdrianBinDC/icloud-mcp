package contacts

import (
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
)

const (
	vCardProdID        = "-//icloud-mcp//EN"
	vCardVersion30     = "3.0"
	fieldAppleABLabel  = "X-ABLABEL"
	fieldAppleABADR    = "X-ABADR"
	fieldAppleShowAs   = "X-ABSHOWAS"
	fieldAppleKind     = "X-ADDRESSBOOKSERVER-KIND"
	paramAppleOmitYear = "X-APPLE-OMIT-YEAR"
	appleOmitYearValue = "1604"
	vCardRevisionStamp = "20060102T150405Z"
)

// AddressBook represents an iCloud CardDAV address book collection.
type AddressBook struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ReadOnly    bool   `json:"read_only,omitempty"`
}

// AddressBookWarning captures a non-fatal per-address-book issue (e.g. a secondary book
// error or a skipped malformed vCard) during multi-contact queries.
type AddressBookWarning struct {
	AddressBookPath string `json:"address_book_path"`
	AddressBookName string `json:"address_book_name,omitempty"`
	Error           string `json:"error"`
}

// SearchContactsResult is the structured, paginated result returned by SearchContacts.
type SearchContactsResult struct {
	Contacts     []ContactSummary     `json:"contacts"`
	Count        int                  `json:"count"`
	TotalMatched int                  `json:"total_matched"`
	HasMore      bool                 `json:"has_more"`
	NextOffset   int                  `json:"next_offset,omitempty"`
	Warnings     []AddressBookWarning `json:"warnings,omitempty"`
}

// LabeledValue represents a typed or custom-labeled email address or phone number.
type LabeledValue struct {
	Type  string `json:"type,omitempty"`
	Label string `json:"label,omitempty"`
	Value string `json:"value"`
}

// PostalAddress represents a structured postal address on a contact.
type PostalAddress struct {
	Type       string `json:"type,omitempty"`
	Label      string `json:"label,omitempty"`
	Street     string `json:"street,omitempty"`
	City       string `json:"city,omitempty"`
	Region     string `json:"region,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Country    string `json:"country,omitempty"`
}

// ContactSummary is a compact representation returned by contact search.
type ContactSummary struct {
	ContactPath     string   `json:"contact_path"`
	AddressBookPath string   `json:"address_book_path,omitempty"`
	UID             string   `json:"uid"`
	ETag            string   `json:"etag,omitempty"`
	FullName        string   `json:"full_name"`
	GivenName       string   `json:"given_name,omitempty"`
	FamilyName      string   `json:"family_name,omitempty"`
	Nickname        string   `json:"nickname,omitempty"`
	Organization    string   `json:"organization,omitempty"`
	Title           string   `json:"title,omitempty"`
	Emails          []string `json:"emails,omitempty"`
	Phones          []string `json:"phones,omitempty"`
	IsGroup         bool     `json:"is_group,omitempty"`
}

// ContactDetail is the complete structured representation of a single contact.
type ContactDetail struct {
	ContactPath     string          `json:"contact_path"`
	AddressBookPath string          `json:"address_book_path,omitempty"`
	UID             string          `json:"uid"`
	ETag            string          `json:"etag,omitempty"`
	DryRun          bool            `json:"dry_run,omitempty"`
	FullName        string          `json:"full_name"`
	GivenName       string          `json:"given_name,omitempty"`
	FamilyName      string          `json:"family_name,omitempty"`
	MiddleName      string          `json:"middle_name,omitempty"`
	Prefix          string          `json:"prefix,omitempty"`
	Suffix          string          `json:"suffix,omitempty"`
	Nickname        string          `json:"nickname,omitempty"`
	Organization    string          `json:"organization,omitempty"`
	Title           string          `json:"title,omitempty"`
	Emails          []LabeledValue  `json:"emails,omitempty"`
	Phones          []LabeledValue  `json:"phones,omitempty"`
	Addresses       []PostalAddress `json:"addresses,omitempty"`
	Birthday        string          `json:"birthday,omitempty"`
	URLs            []string        `json:"urls,omitempty"`
	Note            string          `json:"note,omitempty"`
	HasPhoto        bool            `json:"has_photo,omitempty"`
	IsGroup         bool            `json:"is_group,omitempty"`
	Revision        string          `json:"revision,omitempty"`
}

// isGroupCard detects Apple Contacts group/list vCards stored alongside person contacts
// inside the CardDAV address book collection.
func isGroupCard(card vcard.Card) bool {
	if card == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(card.Value(fieldAppleKind)), "group") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(card.Value(vcard.FieldKind)), "group")
}

// validateDAVResourcePath verifies that raw is a safe, relative CardDAV contact resource path
// (not empty, no scheme/host, no query/fragment, no ".." traversal, and not a collection ending in "/").
func validateDAVResourcePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%w: contact_path is required", ErrValidation)
	}
	if strings.Contains(p, "://") || strings.ContainsAny(p, "?#\r\n") {
		return "", fmt.Errorf("%w: contact_path must be a relative CardDAV resource path", ErrValidation)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: contact_path must start with '/'", ErrValidation)
	}
	if strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("%w: contact_path must point to a contact resource, not an address book collection", ErrValidation)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: contact_path must not contain path traversal segments", ErrValidation)
		}
	}
	return p, nil
}

// validateDAVCollectionPath verifies that raw is a safe, relative CardDAV collection path.
func validateDAVCollectionPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if strings.Contains(p, "://") || strings.ContainsAny(p, "?#\r\n") {
		return "", fmt.Errorf("%w: address_book_path must be a relative CardDAV collection path", ErrValidation)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: address_book_path must start with '/'", ErrValidation)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: address_book_path must not contain path traversal segments", ErrValidation)
		}
	}
	return p, nil
}

func parentCollectionPath(resourcePath string) string {
	p := strings.TrimSpace(resourcePath)
	if p == "" || !strings.HasPrefix(p, "/") {
		return ""
	}
	dir := path.Dir(strings.TrimRight(p, "/"))
	if dir == "." || dir == "" {
		return ""
	}
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	return dir
}

func validateLabeledValues(fieldName string, items []LabeledValue) error {
	for i, item := range items {
		if strings.TrimSpace(item.Value) == "" {
			return fmt.Errorf("%w: %s[%d].value is required", ErrValidation, fieldName, i)
		}
	}
	return nil
}

func validatePostalAddresses(items []PostalAddress) error {
	for i, a := range items {
		if strings.TrimSpace(a.Street) == "" &&
			strings.TrimSpace(a.City) == "" &&
			strings.TrimSpace(a.Region) == "" &&
			strings.TrimSpace(a.PostalCode) == "" &&
			strings.TrimSpace(a.Country) == "" {
			return fmt.Errorf("%w: addresses[%d] must include at least one address field", ErrValidation, i)
		}
	}
	return nil
}

func validateURLs(items []string) error {
	for i, u := range items {
		if strings.TrimSpace(u) == "" {
			return fmt.Errorf("%w: urls[%d] must not be empty", ErrValidation, i)
		}
	}
	return nil
}

func hasUpdateFields(req UpdateContactRequest) bool {
	return req.GivenName != nil ||
		req.FamilyName != nil ||
		req.MiddleName != nil ||
		req.Prefix != nil ||
		req.Suffix != nil ||
		req.FullName != nil ||
		req.Nickname != nil ||
		req.Organization != nil ||
		req.Title != nil ||
		req.Birthday != nil ||
		req.Note != nil ||
		req.Emails != nil ||
		req.Phones != nil ||
		req.Addresses != nil ||
		req.URLs != nil
}

func validateCreateRequest(req CreateContactRequest) error {
	if _, err := validateDAVCollectionPath(req.AddressBookPath); err != nil {
		return err
	}
	if err := validateLabeledValues("emails", req.Emails); err != nil {
		return err
	}
	if err := validateLabeledValues("phones", req.Phones); err != nil {
		return err
	}
	if err := validatePostalAddresses(req.Addresses); err != nil {
		return err
	}
	if err := validateURLs(req.URLs); err != nil {
		return err
	}
	if strings.TrimSpace(req.Birthday) != "" {
		if _, _, err := parseBirthdayInput(req.Birthday); err != nil {
			return err
		}
	}
	if strings.TrimSpace(req.FullName) == "" &&
		strings.TrimSpace(req.GivenName) == "" &&
		strings.TrimSpace(req.FamilyName) == "" &&
		strings.TrimSpace(req.Organization) == "" &&
		firstLabeledValue(req.Emails) == "" &&
		firstLabeledValue(req.Phones) == "" {
		return fmt.Errorf("%w: at least one of full_name, given_name, family_name, organization, emails, or phones is required", ErrValidation)
	}
	return nil
}

func validateUpdateRequest(req UpdateContactRequest) error {
	if _, err := validateDAVResourcePath(req.ContactPath); err != nil {
		return err
	}
	if !hasUpdateFields(req) {
		return fmt.Errorf("%w: at least one field to update is required", ErrValidation)
	}
	if req.Emails != nil {
		if err := validateLabeledValues("emails", req.Emails); err != nil {
			return err
		}
	}
	if req.Phones != nil {
		if err := validateLabeledValues("phones", req.Phones); err != nil {
			return err
		}
	}
	if req.Addresses != nil {
		if err := validatePostalAddresses(req.Addresses); err != nil {
			return err
		}
	}
	if req.URLs != nil {
		if err := validateURLs(req.URLs); err != nil {
			return err
		}
	}
	if req.Birthday != nil && strings.TrimSpace(*req.Birthday) != "" {
		if _, _, err := parseBirthdayInput(*req.Birthday); err != nil {
			return err
		}
	}
	return nil
}

// parseBirthdayInput validates and normalizes a birthday input.
// Accepted formats: YYYY-MM-DD, YYYYMMDD, --MM-DD, or --MMDD (yearless).
// Validation errors intentionally omit the raw input value to prevent PII in logs.
func parseBirthdayInput(raw string) (normalized string, yearless bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, nil
	}
	// Yearless formats: --MM-DD or --MMDD
	if strings.HasPrefix(s, "--") {
		rest := s[2:]
		var mm, dd string
		switch len(rest) {
		case 5: // MM-DD
			if rest[2] != '-' {
				return "", false, fmt.Errorf("%w: invalid birthday format (expected YYYY-MM-DD or --MM-DD)", ErrValidation)
			}
			mm, dd = rest[:2], rest[3:]
		case 4: // MMDD
			mm, dd = rest[:2], rest[2:]
		default:
			return "", false, fmt.Errorf("%w: invalid birthday format (expected YYYY-MM-DD or --MM-DD)", ErrValidation)
		}
		// Validate with a leap year (2004) so --02-29 is allowed while --02-30 is rejected.
		if _, parseErr := time.Parse("2006-01-02", "2004-"+mm+"-"+dd); parseErr != nil {
			return "", false, fmt.Errorf("%w: invalid birthday date (expected YYYY-MM-DD or --MM-DD)", ErrValidation)
		}
		return "--" + mm + "-" + dd, true, nil
	}

	// Full date formats: YYYY-MM-DD or YYYYMMDD
	candidate := s
	if len(s) == 8 && isAllDigits(s) {
		candidate = s[:4] + "-" + s[4:6] + "-" + s[6:8]
	}
	if len(candidate) != 10 {
		return "", false, fmt.Errorf("%w: invalid birthday format (expected YYYY-MM-DD or --MM-DD)", ErrValidation)
	}
	if _, parseErr := time.Parse("2006-01-02", candidate); parseErr != nil {
		return "", false, fmt.Errorf("%w: invalid birthday date (expected YYYY-MM-DD or --MM-DD)", ErrValidation)
	}
	return candidate, false, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func setBirthdayField(card vcard.Card, raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		delete(card, vcard.FieldBirthday)
		return nil
	}
	norm, yearless, err := parseBirthdayInput(s)
	if err != nil {
		return err
	}
	if yearless {
		// Apple iCloud CardDAV vCard 3.0 represents yearless birthdays using
		// BDAY;X-APPLE-OMIT-YEAR=1604;VALUE=date:1604-MM-DD.
		mmdd := strings.TrimPrefix(norm, "--")
		params := make(vcard.Params)
		params.Set(paramAppleOmitYear, appleOmitYearValue)
		params.Set(vcard.ParamValue, "date")
		card.Set(vcard.FieldBirthday, &vcard.Field{
			Value:  appleOmitYearValue + "-" + mmdd,
			Params: params,
		})
		return nil
	}
	card.SetValue(vcard.FieldBirthday, norm)
	return nil
}

func formatBirthdayForRead(card vcard.Card) string {
	f := card.Get(vcard.FieldBirthday)
	if f == nil {
		return ""
	}
	val := strings.TrimSpace(f.Value)
	if val == "" {
		return ""
	}
	// Strip time component if present (e.g. 19900515T000000Z or 1990-05-15T00:00:00Z).
	if idx := strings.IndexAny(val, "Tt"); idx > 0 {
		val = val[:idx]
	}
	// Normalize compact YYYYMMDD -> YYYY-MM-DD and --MMDD -> --MM-DD.
	if len(val) == 8 && isAllDigits(val) {
		val = val[:4] + "-" + val[4:6] + "-" + val[6:8]
	} else if strings.HasPrefix(val, "--") && len(val) == 6 && isAllDigits(val[2:]) {
		val = "--" + val[2:4] + "-" + val[4:6]
	}

	// Detect Apple's X-APPLE-OMIT-YEAR parameter (e.g. 1604-05-15 -> --05-15).
	omitYear := getParamCaseInsensitive(f.Params, paramAppleOmitYear)
	if omitYear != "" && len(val) == 10 && val[4] == '-' && val[:4] == omitYear {
		return "--" + val[5:]
	}
	return val
}

func getParamCaseInsensitive(params vcard.Params, key string) string {
	if params == nil {
		return ""
	}
	for k, vals := range params {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
	}
	return ""
}

// sanitizeStructuredComponent strips leading/trailing whitespace and replaces raw semicolons
// with commas so go-vcard v0.1.0's Name.field()/Address.field() (which join on ";") cannot
// shift structured columns on encode.
func sanitizeStructuredComponent(s string) string {
	v := strings.TrimSpace(s)
	if strings.Contains(v, ";") {
		v = strings.ReplaceAll(v, ";", ",")
	}
	return v
}

// unescapeVCardSemicolons handles go-vcard v0.1.0's valueParser leaving RFC 2426 "\;" intact
// (which would otherwise turn into "\\;" on re-encode when valueFormatter escapes "\").
func unescapeVCardSemicolons(s string) string {
	if !strings.Contains(s, `\;`) {
		return s
	}
	return strings.ReplaceAll(s, `\;`, ";")
}

func normalizeDecodedCardEscapes(card vcard.Card) {
	for _, key := range []string{
		vcard.FieldFormattedName,
		vcard.FieldNote,
		vcard.FieldTitle,
		vcard.FieldNickname,
		fieldAppleABLabel,
	} {
		for _, f := range card[key] {
			if f != nil {
				f.Value = unescapeVCardSemicolons(f.Value)
			}
		}
	}
}

func isEmptyName(n *vcard.Name) bool {
	if n == nil {
		return true
	}
	return strings.TrimSpace(n.FamilyName) == "" &&
		strings.TrimSpace(n.GivenName) == "" &&
		strings.TrimSpace(n.AdditionalName) == "" &&
		strings.TrimSpace(n.HonorificPrefix) == "" &&
		strings.TrimSpace(n.HonorificSuffix) == ""
}

// buildNewVCard creates a valid vCard 3.0 record suitable for iCloud CardDAV.
// It always populates VERSION:3.0, PRODID, UID, REV, FN, and structured N.
func buildNewVCard(uid string, req CreateContactRequest, now time.Time) (vcard.Card, error) {
	if err := validateCreateRequest(req); err != nil {
		return nil, err
	}

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, vCardVersion30)
	card.SetValue(vcard.FieldProductID, vCardProdID)
	card.SetValue(vcard.FieldUID, uid)
	card.SetValue(vcard.FieldRevision, now.UTC().Format(vCardRevisionStamp))

	name := &vcard.Name{
		FamilyName:      sanitizeStructuredComponent(req.FamilyName),
		GivenName:       sanitizeStructuredComponent(req.GivenName),
		AdditionalName:  sanitizeStructuredComponent(req.MiddleName),
		HonorificPrefix: sanitizeStructuredComponent(req.Prefix),
		HonorificSuffix: sanitizeStructuredComponent(req.Suffix),
	}
	// Always set structured N even if all parts are empty (required by iCloud CardDAV).
	card.SetName(name)

	fn := strings.TrimSpace(req.FullName)
	if fn == "" {
		fn = computeFormattedName(name, formatOrganization(req.Organization), firstLabeledValue(req.Emails), firstLabeledValue(req.Phones))
	}
	card.SetValue(vcard.FieldFormattedName, fn)

	if v := strings.TrimSpace(req.Nickname); v != "" {
		card.SetValue(vcard.FieldNickname, v)
	}
	if v := strings.TrimSpace(req.Organization); v != "" {
		card.SetValue(vcard.FieldOrganization, v)
		if isEmptyName(name) {
			// Signal Apple Contacts to render company-only cards as a Company.
			card.SetValue(fieldAppleShowAs, "COMPANY")
		}
	}
	if v := strings.TrimSpace(req.Title); v != "" {
		card.SetValue(vcard.FieldTitle, v)
	}
	if strings.TrimSpace(req.Birthday) != "" {
		if err := setBirthdayField(card, req.Birthday); err != nil {
			return nil, err
		}
	}
	if req.Note != "" {
		card.SetValue(vcard.FieldNote, req.Note)
	}

	if len(req.Emails) > 0 {
		setEmails(card, req.Emails)
	}
	if len(req.Phones) > 0 {
		setPhones(card, req.Phones)
	}
	if len(req.Addresses) > 0 {
		setAddresses(card, req.Addresses)
	}
	if len(req.URLs) > 0 {
		setURLs(card, req.URLs)
	}

	return card, nil
}

// patchVCard applies a non-destructive partial update onto an existing vcard.Card.
// Untouched properties (including PHOTO, UID, and Apple X-AB* fields) are preserved intact.
// Slice fields follow patch semantics: nil = leave unchanged, non-nil empty slice = clear.
func patchVCard(card vcard.Card, req UpdateContactRequest, now time.Time) error {
	if err := validateUpdateRequest(req); err != nil {
		return err
	}

	normalizeDecodedCardEscapes(card)

	if strings.TrimSpace(card.Value(vcard.FieldVersion)) == "" {
		card.SetValue(vcard.FieldVersion, vCardVersion30)
	}
	if strings.TrimSpace(card.Value(vcard.FieldUID)) == "" {
		card.SetValue(vcard.FieldUID, uuid.NewString())
	}

	// Snapshot pre-patch auto-computed FN so org-only / auto-derived FN stays in sync
	// when Organization/Email/Phone changes, while preserving any custom FN.
	oldFN := strings.TrimSpace(card.Value(vcard.FieldFormattedName))
	prevAutoFN := computeFormattedName(
		card.Name(),
		formatOrganization(card.Value(vcard.FieldOrganization)),
		card.Value(vcard.FieldEmail),
		card.Value(vcard.FieldTelephone),
	)

	nameChanged := req.GivenName != nil || req.FamilyName != nil ||
		req.MiddleName != nil || req.Prefix != nil || req.Suffix != nil
	if nameChanged {
		name := card.Name()
		if name == nil {
			name = &vcard.Name{}
		}
		if req.GivenName != nil {
			name.GivenName = sanitizeStructuredComponent(*req.GivenName)
		}
		if req.FamilyName != nil {
			name.FamilyName = sanitizeStructuredComponent(*req.FamilyName)
		}
		if req.MiddleName != nil {
			name.AdditionalName = sanitizeStructuredComponent(*req.MiddleName)
		}
		if req.Prefix != nil {
			name.HonorificPrefix = sanitizeStructuredComponent(*req.Prefix)
		}
		if req.Suffix != nil {
			name.HonorificSuffix = sanitizeStructuredComponent(*req.Suffix)
		}
		card.SetName(name)
	} else if card.Get(vcard.FieldName) == nil {
		card.SetName(&vcard.Name{})
	}

	if req.Nickname != nil {
		setOrDeleteTrimmed(card, vcard.FieldNickname, *req.Nickname)
	}
	if req.Organization != nil {
		setOrDeleteTrimmed(card, vcard.FieldOrganization, *req.Organization)
	}
	if req.Title != nil {
		setOrDeleteTrimmed(card, vcard.FieldTitle, *req.Title)
	}
	if req.Birthday != nil {
		if err := setBirthdayField(card, *req.Birthday); err != nil {
			return err
		}
	}
	if req.Note != nil {
		if *req.Note == "" {
			delete(card, vcard.FieldNote)
		} else {
			card.SetValue(vcard.FieldNote, *req.Note)
		}
	}

	if req.Emails != nil {
		setEmails(card, req.Emails)
	}
	if req.Phones != nil {
		setPhones(card, req.Phones)
	}
	if req.Addresses != nil {
		setAddresses(card, req.Addresses)
	}
	if req.URLs != nil {
		setURLs(card, req.URLs)
	}

	// Update FN: explicit FullName wins; otherwise recompute when structured name changed,
	// FN was empty, or FN previously matched the auto-derived value (e.g. org-only contact).
	if req.FullName != nil {
		if v := strings.TrimSpace(*req.FullName); v != "" {
			card.SetValue(vcard.FieldFormattedName, v)
		} else {
			fn := computeFormattedName(
				card.Name(),
				formatOrganization(card.Value(vcard.FieldOrganization)),
				card.Value(vcard.FieldEmail),
				card.Value(vcard.FieldTelephone),
			)
			card.SetValue(vcard.FieldFormattedName, fn)
		}
	} else if nameChanged || oldFN == "" || strings.EqualFold(oldFN, strings.TrimSpace(prevAutoFN)) {
		fn := computeFormattedName(
			card.Name(),
			formatOrganization(card.Value(vcard.FieldOrganization)),
			card.Value(vcard.FieldEmail),
			card.Value(vcard.FieldTelephone),
		)
		card.SetValue(vcard.FieldFormattedName, fn)
	}

	card.SetValue(vcard.FieldRevision, now.UTC().Format(vCardRevisionStamp))
	return nil
}

func setOrDeleteTrimmed(card vcard.Card, key, val string) {
	v := strings.TrimSpace(val)
	if v == "" {
		delete(card, key)
		return
	}
	card.SetValue(key, v)
}

// deletePropertyAndOrphanLabels removes propKey from card and prunes any Apple
// X-ABLABEL / X-ABADR entries whose itemN group was only referenced by propKey.
// Labels belonging to untouched properties on the card remain intact.
func deletePropertyAndOrphanLabels(card vcard.Card, propKey string) {
	removedGroups := make(map[string]struct{})
	for _, f := range card[propKey] {
		if f != nil && f.Group != "" {
			removedGroups[strings.ToLower(f.Group)] = struct{}{}
		}
	}
	delete(card, propKey)

	if len(removedGroups) == 0 {
		return
	}

	stillUsed := make(map[string]struct{})
	for k, fields := range card {
		if strings.EqualFold(k, fieldAppleABLabel) || strings.EqualFold(k, fieldAppleABADR) {
			continue
		}
		for _, f := range fields {
			if f != nil && f.Group != "" {
				stillUsed[strings.ToLower(f.Group)] = struct{}{}
			}
		}
	}

	for _, metaKey := range []string{fieldAppleABLabel, fieldAppleABADR} {
		existing := card[metaKey]
		if len(existing) == 0 {
			continue
		}
		kept := existing[:0]
		for _, f := range existing {
			if f == nil {
				continue
			}
			g := strings.ToLower(f.Group)
			if _, wasRemoved := removedGroups[g]; wasRemoved {
				if _, used := stillUsed[g]; !used {
					continue
				}
			}
			kept = append(kept, f)
		}
		if len(kept) == 0 {
			delete(card, metaKey)
		} else {
			card[metaKey] = kept
		}
	}
}

func setEmails(card vcard.Card, emails []LabeledValue) {
	deletePropertyAndOrphanLabels(card, vcard.FieldEmail)
	nextGroup := nextItemGroupCounter(card)
	for _, e := range emails {
		val := strings.TrimSpace(e.Value)
		if val == "" {
			continue
		}
		f := &vcard.Field{
			Value:  val,
			Params: make(vcard.Params),
		}
		f.Params.Add(vcard.ParamType, "INTERNET")
		addTypeAndLabel(card, f, e.Type, e.Label, &nextGroup)
		card.Add(vcard.FieldEmail, f)
	}
}

func setPhones(card vcard.Card, phones []LabeledValue) {
	deletePropertyAndOrphanLabels(card, vcard.FieldTelephone)
	nextGroup := nextItemGroupCounter(card)
	for _, p := range phones {
		val := strings.TrimSpace(p.Value)
		if val == "" {
			continue
		}
		f := &vcard.Field{
			Value:  val,
			Params: make(vcard.Params),
		}
		addTypeAndLabel(card, f, p.Type, p.Label, &nextGroup)
		card.Add(vcard.FieldTelephone, f)
	}
}

func setAddresses(card vcard.Card, addrs []PostalAddress) {
	deletePropertyAndOrphanLabels(card, vcard.FieldAddress)
	nextGroup := nextItemGroupCounter(card)
	for _, a := range addrs {
		if strings.TrimSpace(a.Street) == "" &&
			strings.TrimSpace(a.City) == "" &&
			strings.TrimSpace(a.Region) == "" &&
			strings.TrimSpace(a.PostalCode) == "" &&
			strings.TrimSpace(a.Country) == "" {
			continue
		}
		f := &vcard.Field{
			Params: make(vcard.Params),
		}
		addTypeAndLabel(card, f, a.Type, a.Label, &nextGroup)
		card.AddAddress(&vcard.Address{
			Field:         f,
			StreetAddress: sanitizeStructuredComponent(a.Street),
			Locality:      sanitizeStructuredComponent(a.City),
			Region:        sanitizeStructuredComponent(a.Region),
			PostalCode:    sanitizeStructuredComponent(a.PostalCode),
			Country:       sanitizeStructuredComponent(a.Country),
		})
	}
}

func setURLs(card vcard.Card, urls []string) {
	deletePropertyAndOrphanLabels(card, vcard.FieldURL)
	for _, u := range urls {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			card.AddValue(vcard.FieldURL, trimmed)
		}
	}
}

func addTypeParamUnique(f *vcard.Field, rawType string) {
	for _, norm := range normalizeVCardTypes(rawType) {
		exists := false
		for _, cur := range f.Params[vcard.ParamType] {
			if strings.EqualFold(cur, norm) {
				exists = true
				break
			}
		}
		if !exists {
			f.Params.Add(vcard.ParamType, norm)
		}
	}
}

func normalizeVCardTypes(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t == "" {
			continue
		}
		upper := strings.ToUpper(t)
		if upper == "MOBILE" {
			upper = "CELL"
		}
		if _, dup := seen[upper]; dup {
			continue
		}
		seen[upper] = struct{}{}
		out = append(out, upper)
	}
	return out
}

func addTypeAndLabel(card vcard.Card, f *vcard.Field, typ, label string, nextGroup *int) {
	typ = strings.TrimSpace(typ)
	label = strings.TrimSpace(label)

	if typ != "" {
		addTypeParamUnique(f, typ)
	} else if label != "" && isStandardVCardType(label) {
		addTypeParamUnique(f, label)
	}

	if label != "" && !strings.EqualFold(label, typ) && (!isStandardVCardType(label) || typ != "") {
		group := fmt.Sprintf("item%d", *nextGroup)
		*nextGroup++
		f.Group = group
		card.Add(fieldAppleABLabel, &vcard.Field{
			Group: group,
			Value: label,
		})
	}
}

func isStandardVCardType(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "home", "work", "cell", "mobile", "fax", "pager", "voice", "main", "other", "pref":
		return true
	default:
		return false
	}
}

func nextItemGroupCounter(card vcard.Card) int {
	maxIdx := 0
	for _, fields := range card {
		for _, f := range fields {
			if f == nil {
				continue
			}
			g := strings.ToLower(f.Group)
			if strings.HasPrefix(g, "item") {
				var idx int
				if _, err := fmt.Sscanf(g, "item%d", &idx); err == nil && idx > maxIdx {
					maxIdx = idx
				}
			}
		}
	}
	return maxIdx + 1
}

func computeFormattedName(name *vcard.Name, org, firstEmail, firstPhone string) string {
	if name != nil {
		parts := make([]string, 0, 5)
		for _, part := range []string{
			name.HonorificPrefix,
			name.GivenName,
			name.AdditionalName,
			name.FamilyName,
			name.HonorificSuffix,
		} {
			if p := strings.TrimSpace(part); p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	if v := strings.TrimSpace(org); v != "" {
		return v
	}
	if v := strings.TrimSpace(firstEmail); v != "" {
		return v
	}
	if v := strings.TrimSpace(firstPhone); v != "" {
		return v
	}
	return "Unnamed Contact"
}

func firstLabeledValue(items []LabeledValue) string {
	for _, item := range items {
		if v := strings.TrimSpace(item.Value); v != "" {
			return v
		}
	}
	return ""
}

func cardToSummary(contactPath, etag, bookPath string, card vcard.Card) ContactSummary {
	if bookPath == "" {
		bookPath = parentCollectionPath(contactPath)
	}
	name := card.Name()
	var given, family string
	if name != nil {
		given = strings.TrimSpace(name.GivenName)
		family = strings.TrimSpace(name.FamilyName)
	}

	org := formatOrganization(card.Value(vcard.FieldOrganization))
	fn := strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldFormattedName)))
	if fn == "" {
		fn = computeFormattedName(name, org, card.Value(vcard.FieldEmail), card.Value(vcard.FieldTelephone))
	}

	var emails []string
	for _, f := range card[vcard.FieldEmail] {
		if v := strings.TrimSpace(f.Value); v != "" {
			emails = append(emails, v)
		}
	}

	var phones []string
	for _, f := range card[vcard.FieldTelephone] {
		if v := strings.TrimSpace(f.Value); v != "" {
			phones = append(phones, v)
		}
	}

	return ContactSummary{
		ContactPath:     contactPath,
		AddressBookPath: bookPath,
		UID:             strings.TrimSpace(card.Value(vcard.FieldUID)),
		ETag:            etag,
		FullName:        fn,
		GivenName:       given,
		FamilyName:      family,
		Nickname:        strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldNickname))),
		Organization:    org,
		Title:           strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldTitle))),
		Emails:          emails,
		Phones:          phones,
		IsGroup:         isGroupCard(card),
	}
}

func cardToDetail(contactPath, etag, bookPath string, card vcard.Card) *ContactDetail {
	if bookPath == "" {
		bookPath = parentCollectionPath(contactPath)
	}
	groupLabels := extractAppleGroupLabels(card)
	name := card.Name()
	var given, family, middle, prefix, suffix string
	if name != nil {
		given = strings.TrimSpace(name.GivenName)
		family = strings.TrimSpace(name.FamilyName)
		middle = strings.TrimSpace(name.AdditionalName)
		prefix = strings.TrimSpace(name.HonorificPrefix)
		suffix = strings.TrimSpace(name.HonorificSuffix)
	}

	org := formatOrganization(card.Value(vcard.FieldOrganization))
	fn := strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldFormattedName)))
	if fn == "" {
		fn = computeFormattedName(name, org, card.Value(vcard.FieldEmail), card.Value(vcard.FieldTelephone))
	}

	var emails []LabeledValue
	for _, f := range card[vcard.FieldEmail] {
		val := strings.TrimSpace(f.Value)
		if val == "" {
			continue
		}
		emails = append(emails, LabeledValue{
			Type:  extractFieldType(f),
			Label: groupLabels[strings.ToLower(f.Group)],
			Value: val,
		})
	}

	var phones []LabeledValue
	for _, f := range card[vcard.FieldTelephone] {
		val := strings.TrimSpace(f.Value)
		if val == "" {
			continue
		}
		phones = append(phones, LabeledValue{
			Type:  extractFieldType(f),
			Label: groupLabels[strings.ToLower(f.Group)],
			Value: val,
		})
	}

	var addresses []PostalAddress
	for _, a := range card.Addresses() {
		var typ, label string
		if a.Field != nil {
			typ = extractFieldType(a.Field)
			label = groupLabels[strings.ToLower(a.Group)]
		}
		var streetParts []string
		if po := strings.TrimSpace(a.PostOfficeBox); po != "" {
			streetParts = append(streetParts, po)
		}
		if st := strings.TrimSpace(a.StreetAddress); st != "" {
			streetParts = append(streetParts, st)
		}
		if ext := strings.TrimSpace(a.ExtendedAddress); ext != "" {
			streetParts = append(streetParts, ext)
		}
		addresses = append(addresses, PostalAddress{
			Type:       typ,
			Label:      label,
			Street:     strings.Join(streetParts, ", "),
			City:       strings.TrimSpace(a.Locality),
			Region:     strings.TrimSpace(a.Region),
			PostalCode: strings.TrimSpace(a.PostalCode),
			Country:    strings.TrimSpace(a.Country),
		})
	}

	var urls []string
	for _, f := range card[vcard.FieldURL] {
		if v := strings.TrimSpace(f.Value); v != "" {
			urls = append(urls, v)
		}
	}

	return &ContactDetail{
		ContactPath:     contactPath,
		AddressBookPath: bookPath,
		UID:             strings.TrimSpace(card.Value(vcard.FieldUID)),
		ETag:            etag,
		FullName:        fn,
		GivenName:       given,
		FamilyName:      family,
		MiddleName:      middle,
		Prefix:          prefix,
		Suffix:          suffix,
		Nickname:        strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldNickname))),
		Organization:    org,
		Title:           strings.TrimSpace(unescapeVCardSemicolons(card.Value(vcard.FieldTitle))),
		Emails:          emails,
		Phones:          phones,
		Addresses:       addresses,
		Birthday:        formatBirthdayForRead(card),
		URLs:            urls,
		Note:            unescapeVCardSemicolons(card.Value(vcard.FieldNote)),
		HasPhoto:        len(card[vcard.FieldPhoto]) > 0,
		IsGroup:         isGroupCard(card),
		Revision:        strings.TrimSpace(card.Value(vcard.FieldRevision)),
	}
}

func extractAppleGroupLabels(card vcard.Card) map[string]string {
	labels := make(map[string]string)
	for _, f := range card[fieldAppleABLabel] {
		if f == nil || f.Group == "" {
			continue
		}
		val := strings.TrimSpace(unescapeVCardSemicolons(f.Value))
		if strings.HasPrefix(val, "_$!<") && strings.HasSuffix(val, ">!$_") {
			val = strings.TrimSuffix(strings.TrimPrefix(val, "_$!<"), ">!$_")
		}
		if val != "" {
			labels[strings.ToLower(f.Group)] = val
		}
	}
	return labels
}

func extractFieldType(f *vcard.Field) string {
	if f == nil || f.Params == nil {
		return ""
	}
	types := f.Params[vcard.ParamType]
	if len(types) == 0 {
		return ""
	}
	var fallback string
	for _, raw := range types {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if t == "mobile" {
			t = "cell"
		}
		if fallback == "" {
			fallback = t
		}
		// Prefer semantic labels (home, work, cell, etc.) over transport boilerplate.
		if t != "internet" && t != "pref" && t != "voice" {
			return t
		}
	}
	return fallback
}

func formatOrganization(raw string) string {
	const sentinel = "\x00SC\x00"
	escaped := strings.ReplaceAll(raw, `\;`, sentinel)
	parts := strings.Split(escaped, ";")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ReplaceAll(p, sentinel, ";")
		if v := strings.TrimSpace(p); v != "" {
			cleaned = append(cleaned, v)
		}
	}
	return strings.Join(cleaned, ", ")
}

// normalizeDigits strips all non-digit characters for phone number matching.
// For example, "(555) 123-4567" becomes "5551234567".
func normalizeDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func containsLetters(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// matchesContactQuery checks whether card matches a search query using case-insensitive
// multi-token AND matching across FN, N, EMAIL, TEL, ORG, TITLE, NICKNAME, NOTE, ADR,
// URL, CATEGORIES, and X-ABLABEL, plus phone-digits-normalized matching against TEL values.
func matchesContactQuery(card vcard.Card, query string) bool {
	q := strings.TrimSpace(query)
	if q == "" {
		return true
	}

	// Fast path for pure phone-number queries (e.g. "(555) 123-4567" or "800-555-0199"):
	// match full contiguous normalized digits against a single TEL value.
	qDigits := normalizeDigits(q)
	if qDigits != "" && !containsLetters(q) {
		for _, f := range card[vcard.FieldTelephone] {
			if telDigits := normalizeDigits(f.Value); telDigits != "" && strings.Contains(telDigits, qDigits) {
				return true
			}
		}
	}

	candidates := make([]string, 0, 16)
	addCandidate := func(s string) {
		if v := strings.TrimSpace(unescapeVCardSemicolons(s)); v != "" {
			candidates = append(candidates, strings.ToLower(v))
		}
	}

	addCandidate(card.Value(vcard.FieldFormattedName))
	addCandidate(card.Value(vcard.FieldName))
	addCandidate(formatOrganization(card.Value(vcard.FieldOrganization)))
	addCandidate(card.Value(vcard.FieldTitle))
	addCandidate(card.Value(vcard.FieldNickname))
	addCandidate(card.Value(vcard.FieldNote))

	if name := card.Name(); name != nil {
		addCandidate(name.GivenName)
		addCandidate(name.FamilyName)
		addCandidate(name.AdditionalName)
		addCandidate(strings.TrimSpace(name.GivenName + " " + name.FamilyName))
		addCandidate(strings.TrimSpace(name.FamilyName + " " + name.GivenName))
	}
	for _, f := range card[vcard.FieldEmail] {
		addCandidate(f.Value)
	}
	var telDigitsList []string
	for _, f := range card[vcard.FieldTelephone] {
		addCandidate(f.Value)
		if d := normalizeDigits(f.Value); d != "" {
			telDigitsList = append(telDigitsList, d)
		}
	}
	for _, a := range card.Addresses() {
		addCandidate(a.PostOfficeBox)
		addCandidate(a.ExtendedAddress)
		addCandidate(a.StreetAddress)
		addCandidate(a.Locality)
		addCandidate(a.Region)
		addCandidate(a.PostalCode)
		addCandidate(a.Country)
	}
	for _, f := range card[vcard.FieldURL] {
		addCandidate(f.Value)
	}
	for _, cat := range card.Categories() {
		addCandidate(cat)
	}
	for _, label := range extractAppleGroupLabels(card) {
		addCandidate(label)
	}

	// Single-phrase substring check first, then multi-token AND matching across all fields.
	qLower := strings.ToLower(q)
	for _, c := range candidates {
		if strings.Contains(c, qLower) {
			return true
		}
	}

	tokens := strings.Fields(qLower)
	if len(tokens) <= 1 {
		return false
	}
	for _, tok := range tokens {
		matched := false
		for _, c := range candidates {
			if strings.Contains(c, tok) {
				matched = true
				break
			}
		}
		if !matched && !containsLetters(tok) {
			if td := normalizeDigits(tok); td != "" {
				for _, telDigits := range telDigitsList {
					if strings.Contains(telDigits, td) {
						matched = true
						break
					}
				}
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
