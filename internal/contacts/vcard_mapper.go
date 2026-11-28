package contacts

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-vcard"
)

const (
	vCardProdID        = "-//icloud-mcp//EN"
	vCardVersion30     = "3.0"
	fieldAppleABLabel  = "X-ABLABEL"
	vCardRevisionStamp = "20060102T150405Z"
)

// AddressBook represents an iCloud CardDAV address book collection.
type AddressBook struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ReadOnly    bool   `json:"read_only,omitempty"`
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
	ContactPath  string   `json:"contact_path"`
	UID          string   `json:"uid"`
	FullName     string   `json:"full_name"`
	GivenName    string   `json:"given_name,omitempty"`
	FamilyName   string   `json:"family_name,omitempty"`
	Nickname     string   `json:"nickname,omitempty"`
	Organization string   `json:"organization,omitempty"`
	Title        string   `json:"title,omitempty"`
	Emails       []string `json:"emails,omitempty"`
	Phones       []string `json:"phones,omitempty"`
}

// ContactDetail is the complete structured representation of a single contact.
type ContactDetail struct {
	ContactPath  string          `json:"contact_path"`
	UID          string          `json:"uid"`
	ETag         string          `json:"etag,omitempty"`
	FullName     string          `json:"full_name"`
	GivenName    string          `json:"given_name,omitempty"`
	FamilyName   string          `json:"family_name,omitempty"`
	MiddleName   string          `json:"middle_name,omitempty"`
	Prefix       string          `json:"prefix,omitempty"`
	Suffix       string          `json:"suffix,omitempty"`
	Nickname     string          `json:"nickname,omitempty"`
	Organization string          `json:"organization,omitempty"`
	Title        string          `json:"title,omitempty"`
	Emails       []LabeledValue  `json:"emails,omitempty"`
	Phones       []LabeledValue  `json:"phones,omitempty"`
	Addresses    []PostalAddress `json:"addresses,omitempty"`
	Birthday     string          `json:"birthday,omitempty"`
	URLs         []string        `json:"urls,omitempty"`
	Note         string          `json:"note,omitempty"`
	HasPhoto     bool            `json:"has_photo,omitempty"`
	Revision     string          `json:"revision,omitempty"`
}

// buildNewVCard creates a valid vCard 3.0 record suitable for iCloud CardDAV.
// It always populates VERSION:3.0, PRODID, UID, REV, FN, and structured N.
func buildNewVCard(uid string, req CreateContactRequest, now time.Time) vcard.Card {
	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, vCardVersion30)
	card.SetValue(vcard.FieldProductID, vCardProdID)
	card.SetValue(vcard.FieldUID, uid)
	card.SetValue(vcard.FieldRevision, now.UTC().Format(vCardRevisionStamp))

	name := &vcard.Name{
		FamilyName:      strings.TrimSpace(req.FamilyName),
		GivenName:       strings.TrimSpace(req.GivenName),
		AdditionalName:  strings.TrimSpace(req.MiddleName),
		HonorificPrefix: strings.TrimSpace(req.Prefix),
		HonorificSuffix: strings.TrimSpace(req.Suffix),
	}
	// Always set structured N even if all parts are empty (required by iCloud CardDAV).
	card.SetName(name)

	fn := strings.TrimSpace(req.FullName)
	if fn == "" {
		fn = computeFormattedName(name, req.Organization, firstLabeledValue(req.Emails), firstLabeledValue(req.Phones))
	}
	card.SetValue(vcard.FieldFormattedName, fn)

	if v := strings.TrimSpace(req.Nickname); v != "" {
		card.SetValue(vcard.FieldNickname, v)
	}
	if v := strings.TrimSpace(req.Organization); v != "" {
		card.SetValue(vcard.FieldOrganization, v)
	}
	if v := strings.TrimSpace(req.Title); v != "" {
		card.SetValue(vcard.FieldTitle, v)
	}
	if v := strings.TrimSpace(req.Birthday); v != "" {
		card.SetValue(vcard.FieldBirthday, v)
	}
	if req.Note != "" {
		card.SetValue(vcard.FieldNote, req.Note)
	}

	nextGroup := nextItemGroupCounter(card)
	if len(req.Emails) > 0 {
		setEmails(card, req.Emails, &nextGroup)
	}
	if len(req.Phones) > 0 {
		setPhones(card, req.Phones, &nextGroup)
	}
	if len(req.Addresses) > 0 {
		setAddresses(card, req.Addresses, &nextGroup)
	}
	if len(req.URLs) > 0 {
		setURLs(card, req.URLs)
	}

	return card
}

// patchVCard applies a non-destructive partial update onto an existing vcard.Card.
// Untouched properties (including PHOTO, UID, and Apple X-AB* fields) are preserved intact.
// Slice fields follow patch semantics: nil = leave unchanged, non-nil empty slice = clear.
func patchVCard(card vcard.Card, req UpdateContactRequest, now time.Time) {
	if card.Get(vcard.FieldVersion) == nil {
		card.SetValue(vcard.FieldVersion, vCardVersion30)
	}

	nameChanged := req.GivenName != nil || req.FamilyName != nil ||
		req.MiddleName != nil || req.Prefix != nil || req.Suffix != nil
	if nameChanged {
		name := card.Name()
		if name == nil {
			name = &vcard.Name{}
		}
		if req.GivenName != nil {
			name.GivenName = strings.TrimSpace(*req.GivenName)
		}
		if req.FamilyName != nil {
			name.FamilyName = strings.TrimSpace(*req.FamilyName)
		}
		if req.MiddleName != nil {
			name.AdditionalName = strings.TrimSpace(*req.MiddleName)
		}
		if req.Prefix != nil {
			name.HonorificPrefix = strings.TrimSpace(*req.Prefix)
		}
		if req.Suffix != nil {
			name.HonorificSuffix = strings.TrimSpace(*req.Suffix)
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
		setOrDeleteTrimmed(card, vcard.FieldBirthday, *req.Birthday)
	}
	if req.Note != nil {
		if *req.Note == "" {
			delete(card, vcard.FieldNote)
		} else {
			card.SetValue(vcard.FieldNote, *req.Note)
		}
	}

	nextGroup := nextItemGroupCounter(card)
	if req.Emails != nil {
		setEmails(card, req.Emails, &nextGroup)
	}
	if req.Phones != nil {
		setPhones(card, req.Phones, &nextGroup)
	}
	if req.Addresses != nil {
		setAddresses(card, req.Addresses, &nextGroup)
	}
	if req.URLs != nil {
		setURLs(card, req.URLs)
	}

	// Update FN: explicit FullName wins; otherwise recompute cleanly if structured name changed.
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
	} else if nameChanged || strings.TrimSpace(card.Value(vcard.FieldFormattedName)) == "" {
		fn := computeFormattedName(
			card.Name(),
			formatOrganization(card.Value(vcard.FieldOrganization)),
			card.Value(vcard.FieldEmail),
			card.Value(vcard.FieldTelephone),
		)
		card.SetValue(vcard.FieldFormattedName, fn)
	}

	card.SetValue(vcard.FieldRevision, now.UTC().Format(vCardRevisionStamp))
}

func setOrDeleteTrimmed(card vcard.Card, key, val string) {
	v := strings.TrimSpace(val)
	if v == "" {
		delete(card, key)
		return
	}
	card.SetValue(key, v)
}

func setEmails(card vcard.Card, emails []LabeledValue, nextGroup *int) {
	delete(card, vcard.FieldEmail)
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
		addTypeAndLabel(card, f, e.Type, e.Label, nextGroup)
		card.Add(vcard.FieldEmail, f)
	}
}

func setPhones(card vcard.Card, phones []LabeledValue, nextGroup *int) {
	delete(card, vcard.FieldTelephone)
	for _, p := range phones {
		val := strings.TrimSpace(p.Value)
		if val == "" {
			continue
		}
		f := &vcard.Field{
			Value:  val,
			Params: make(vcard.Params),
		}
		addTypeAndLabel(card, f, p.Type, p.Label, nextGroup)
		card.Add(vcard.FieldTelephone, f)
	}
}

func setAddresses(card vcard.Card, addrs []PostalAddress, nextGroup *int) {
	delete(card, vcard.FieldAddress)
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
		addTypeAndLabel(card, f, a.Type, a.Label, nextGroup)
		card.AddAddress(&vcard.Address{
			Field:         f,
			StreetAddress: strings.TrimSpace(a.Street),
			Locality:      strings.TrimSpace(a.City),
			Region:        strings.TrimSpace(a.Region),
			PostalCode:    strings.TrimSpace(a.PostalCode),
			Country:       strings.TrimSpace(a.Country),
		})
	}
}

func setURLs(card vcard.Card, urls []string) {
	delete(card, vcard.FieldURL)
	for _, u := range urls {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			card.AddValue(vcard.FieldURL, trimmed)
		}
	}
}

func addTypeAndLabel(card vcard.Card, f *vcard.Field, typ, label string, nextGroup *int) {
	typ = strings.TrimSpace(typ)
	label = strings.TrimSpace(label)

	if typ != "" {
		f.Params.Add(vcard.ParamType, strings.ToUpper(typ))
	} else if label != "" && isStandardVCardType(label) {
		f.Params.Add(vcard.ParamType, strings.ToUpper(label))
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

func cardToSummary(contactPath string, card vcard.Card) ContactSummary {
	name := card.Name()
	var given, family string
	if name != nil {
		given = strings.TrimSpace(name.GivenName)
		family = strings.TrimSpace(name.FamilyName)
	}

	org := formatOrganization(card.Value(vcard.FieldOrganization))
	fn := strings.TrimSpace(card.Value(vcard.FieldFormattedName))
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
		ContactPath:  contactPath,
		UID:          strings.TrimSpace(card.Value(vcard.FieldUID)),
		FullName:     fn,
		GivenName:    given,
		FamilyName:   family,
		Nickname:     strings.TrimSpace(card.Value(vcard.FieldNickname)),
		Organization: org,
		Title:        strings.TrimSpace(card.Value(vcard.FieldTitle)),
		Emails:       emails,
		Phones:       phones,
	}
}

func cardToDetail(contactPath, etag string, card vcard.Card) *ContactDetail {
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
	fn := strings.TrimSpace(card.Value(vcard.FieldFormattedName))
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
			label = groupLabels[strings.ToLower(a.Field.Group)]
		}
		street := strings.TrimSpace(a.StreetAddress)
		if ext := strings.TrimSpace(a.ExtendedAddress); ext != "" {
			if street != "" {
				street = street + ", " + ext
			} else {
				street = ext
			}
		}
		addresses = append(addresses, PostalAddress{
			Type:       typ,
			Label:      label,
			Street:     street,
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
		ContactPath:  contactPath,
		UID:          strings.TrimSpace(card.Value(vcard.FieldUID)),
		ETag:         etag,
		FullName:     fn,
		GivenName:    given,
		FamilyName:   family,
		MiddleName:   middle,
		Prefix:       prefix,
		Suffix:       suffix,
		Nickname:     strings.TrimSpace(card.Value(vcard.FieldNickname)),
		Organization: org,
		Title:        strings.TrimSpace(card.Value(vcard.FieldTitle)),
		Emails:       emails,
		Phones:       phones,
		Addresses:    addresses,
		Birthday:     strings.TrimSpace(card.Value(vcard.FieldBirthday)),
		URLs:         urls,
		Note:         card.Value(vcard.FieldNote),
		HasPhoto:     len(card[vcard.FieldPhoto]) > 0,
		Revision:     strings.TrimSpace(card.Value(vcard.FieldRevision)),
	}
}

func extractAppleGroupLabels(card vcard.Card) map[string]string {
	labels := make(map[string]string)
	for _, f := range card[fieldAppleABLabel] {
		if f.Group == "" {
			continue
		}
		val := strings.TrimSpace(f.Value)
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
	parts := strings.Split(raw, ";")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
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
// substring matching across FN, N, EMAIL, TEL, ORG, NICKNAME, and NOTE, plus
// phone-digits-normalized matching against TEL values.
func matchesContactQuery(card vcard.Card, query string) bool {
	q := strings.TrimSpace(query)
	if q == "" {
		return true
	}

	qLower := strings.ToLower(q)
	qDigits := normalizeDigits(q)
	matchDigits := qDigits != "" && !containsLetters(q)

	candidates := []string{
		card.Value(vcard.FieldFormattedName),
		card.Value(vcard.FieldName),
		card.Value(vcard.FieldOrganization),
		card.Value(vcard.FieldNickname),
		card.Value(vcard.FieldNote),
	}
	if name := card.Name(); name != nil {
		candidates = append(candidates,
			name.GivenName,
			name.FamilyName,
			name.AdditionalName,
			strings.TrimSpace(name.GivenName+" "+name.FamilyName),
			strings.TrimSpace(name.FamilyName+" "+name.GivenName),
		)
	}
	for _, f := range card[vcard.FieldEmail] {
		candidates = append(candidates, f.Value)
	}
	for _, f := range card[vcard.FieldTelephone] {
		candidates = append(candidates, f.Value)
		if matchDigits {
			if telDigits := normalizeDigits(f.Value); telDigits != "" && strings.Contains(telDigits, qDigits) {
				return true
			}
		}
	}

	for _, c := range candidates {
		if c != "" && strings.Contains(strings.ToLower(c), qLower) {
			return true
		}
	}
	return false
}
