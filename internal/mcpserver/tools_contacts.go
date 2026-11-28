package mcpserver

import (
	"context"
	"log/slog"

	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listAddressBooksArgs struct{}

type searchContactsArgs struct {
	Query           string `json:"query,omitempty" jsonschema:"Optional search text (case-insensitive across name, email, org, nickname, note, and phone digits)"`
	AddressBookPath string `json:"address_book_path,omitempty" jsonschema:"Optional CardDAV address book path; searches all address books if omitted"`
	Limit           int    `json:"limit,omitempty" jsonschema:"Maximum contacts to return (default 50, max 200)"`
}

type getContactArgs struct {
	ContactPath     string `json:"contact_path,omitempty" jsonschema:"Direct CardDAV contact resource path (.vcf)"`
	AddressBookPath string `json:"address_book_path,omitempty" jsonschema:"Optional address book path when looking up by uid"`
	UID             string `json:"uid,omitempty" jsonschema:"Contact UID (used if contact_path is omitted)"`
}

type labeledValueArg struct {
	Type  string `json:"type,omitempty" jsonschema:"Standard type such as WORK, HOME, CELL, OTHER"`
	Label string `json:"label,omitempty" jsonschema:"Optional custom label"`
	Value string `json:"value" jsonschema:"Email address or phone number"`
}

type postalAddressArg struct {
	Type       string `json:"type,omitempty" jsonschema:"Address type such as HOME, WORK"`
	Label      string `json:"label,omitempty" jsonschema:"Optional custom label"`
	Street     string `json:"street,omitempty" jsonschema:"Street address"`
	City       string `json:"city,omitempty" jsonschema:"City / locality"`
	Region     string `json:"region,omitempty" jsonschema:"State / province / region"`
	PostalCode string `json:"postal_code,omitempty" jsonschema:"ZIP / postal code"`
	Country    string `json:"country,omitempty" jsonschema:"Country"`
}

type createContactArgs struct {
	AddressBookPath string             `json:"address_book_path,omitempty" jsonschema:"Optional target CardDAV address book path (auto-selects default if omitted)"`
	GivenName       string             `json:"given_name,omitempty" jsonschema:"First / given name"`
	FamilyName      string             `json:"family_name,omitempty" jsonschema:"Last / family name"`
	MiddleName      string             `json:"middle_name,omitempty" jsonschema:"Middle / additional name"`
	Prefix          string             `json:"prefix,omitempty" jsonschema:"Honorific prefix (e.g. Dr.)"`
	Suffix          string             `json:"suffix,omitempty" jsonschema:"Honorific suffix (e.g. Jr.)"`
	FullName        string             `json:"full_name,omitempty" jsonschema:"Formatted full name (auto-computed if omitted)"`
	Nickname        string             `json:"nickname,omitempty" jsonschema:"Optional nickname"`
	Organization    string             `json:"organization,omitempty" jsonschema:"Company / organization"`
	Title           string             `json:"title,omitempty" jsonschema:"Job title"`
	Emails          []labeledValueArg  `json:"emails,omitempty" jsonschema:"Email addresses"`
	Phones          []labeledValueArg  `json:"phones,omitempty" jsonschema:"Phone numbers"`
	Addresses       []postalAddressArg `json:"addresses,omitempty" jsonschema:"Postal addresses"`
	Birthday        string             `json:"birthday,omitempty" jsonschema:"Birthday in YYYY-MM-DD format"`
	URLs            []string           `json:"urls,omitempty" jsonschema:"Websites / URLs"`
	Note            string             `json:"note,omitempty" jsonschema:"Contact notes"`
}

type updateContactArgs struct {
	ContactPath  string             `json:"contact_path" jsonschema:"CardDAV resource path of the contact (.vcf) to patch"`
	GivenName    *string            `json:"given_name,omitempty" jsonschema:"Updated first / given name"`
	FamilyName   *string            `json:"family_name,omitempty" jsonschema:"Updated last / family name"`
	MiddleName   *string            `json:"middle_name,omitempty" jsonschema:"Updated middle name"`
	Prefix       *string            `json:"prefix,omitempty" jsonschema:"Updated prefix"`
	Suffix       *string            `json:"suffix,omitempty" jsonschema:"Updated suffix"`
	FullName     *string            `json:"full_name,omitempty" jsonschema:"Updated formatted full name"`
	Nickname     *string            `json:"nickname,omitempty" jsonschema:"Updated nickname"`
	Organization *string            `json:"organization,omitempty" jsonschema:"Updated company / organization"`
	Title        *string            `json:"title,omitempty" jsonschema:"Updated job title"`
	Emails       []labeledValueArg  `json:"emails,omitempty" jsonschema:"Replacement email list (omit to leave unchanged, empty array to clear)"`
	Phones       []labeledValueArg  `json:"phones,omitempty" jsonschema:"Replacement phone list (omit to leave unchanged, empty array to clear)"`
	Addresses    []postalAddressArg `json:"addresses,omitempty" jsonschema:"Replacement postal address list (omit to leave unchanged, empty array to clear)"`
	Birthday     *string            `json:"birthday,omitempty" jsonschema:"Updated birthday (YYYY-MM-DD; empty string clears)"`
	URLs         []string           `json:"urls,omitempty" jsonschema:"Replacement URLs (omit to leave unchanged, empty array to clear)"`
	Note         *string            `json:"note,omitempty" jsonschema:"Updated notes (empty string clears)"`
}

type deleteContactArgs struct {
	ContactPath string `json:"contact_path" jsonschema:"CardDAV resource path of the contact (.vcf) to delete"`
}

func mapLabeledValues(in []labeledValueArg) []contacts.LabeledValue {
	if in == nil {
		return nil
	}
	out := make([]contacts.LabeledValue, len(in))
	for i, v := range in {
		out[i] = contacts.LabeledValue{
			Type:  v.Type,
			Label: v.Label,
			Value: v.Value,
		}
	}
	return out
}

func mapPostalAddresses(in []postalAddressArg) []contacts.PostalAddress {
	if in == nil {
		return nil
	}
	out := make([]contacts.PostalAddress, len(in))
	for i, a := range in {
		out[i] = contacts.PostalAddress{
			Type:       a.Type,
			Label:      a.Label,
			Street:     a.Street,
			City:       a.City,
			Region:     a.Region,
			PostalCode: a.PostalCode,
			Country:    a.Country,
		}
	}
	return out
}

func countUpdatedContactFields(args updateContactArgs) int {
	n := 0
	for _, p := range []*string{
		args.GivenName, args.FamilyName, args.MiddleName, args.Prefix, args.Suffix,
		args.FullName, args.Nickname, args.Organization, args.Title, args.Birthday, args.Note,
	} {
		if p != nil {
			n++
		}
	}
	if args.Emails != nil {
		n++
	}
	if args.Phones != nil {
		n++
	}
	if args.Addresses != nil {
		n++
	}
	if args.URLs != nil {
		n++
	}
	return n
}

func registerContactsTools(srv *mcp.Server, deps Deps) {
	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_list_address_books",
		Description: "List all Apple iCloud Contacts CardDAV address books.",
	}, func(ctx context.Context, _ listAddressBooksArgs, meta *toolMeta) (any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		books, err := deps.Contacts.ListAddressBooks(ctx)
		if err != nil {
			return nil, err
		}
		if books == nil {
			books = []contacts.AddressBook{}
		}
		meta.Add(slog.Int("result_count", len(books)))
		return map[string]any{"address_books": books}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_search_contacts",
		Description: "Search Apple iCloud Contacts by name, email, organization, note, or phone digits.",
	}, func(ctx context.Context, args searchContactsArgs, meta *toolMeta) (any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		meta.Add(slog.Bool("has_query", args.Query != ""))
		meta.Add(slog.Bool("all_address_books", args.AddressBookPath == ""))
		meta.Add(slog.Int("limit", args.Limit))

		results, err := deps.Contacts.SearchContacts(ctx, contacts.SearchContactsRequest{
			Query:           args.Query,
			AddressBookPath: args.AddressBookPath,
			Limit:           args.Limit,
		})
		if err != nil {
			return nil, err
		}
		if results == nil {
			results = []contacts.ContactSummary{}
		}
		meta.Add(slog.Int("result_count", len(results)))
		return map[string]any{"contacts": results, "count": len(results)}, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_get_contact",
		Description: "Fetch full vCard details for a single iCloud Contact by contact_path or uid.",
	}, func(ctx context.Context, args getContactArgs, meta *toolMeta) (any, error) {
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		meta.Add(slog.Bool("by_uid", args.ContactPath == "" && args.UID != ""))

		detail, err := deps.Contacts.GetContact(ctx, contacts.GetContactRequest{
			ContactPath:     args.ContactPath,
			AddressBookPath: args.AddressBookPath,
			UID:             args.UID,
		})
		if err != nil {
			return nil, err
		}
		meta.Add(slog.Bool("has_photo", detail.HasPhoto))
		meta.Add(slog.Int("email_count", len(detail.Emails)))
		meta.Add(slog.Int("phone_count", len(detail.Phones)))
		return detail, nil
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_create_contact",
		Description: "Create a new vCard 3.0 contact in Apple iCloud Contacts via CardDAV.",
	}, func(ctx context.Context, args createContactArgs, meta *toolMeta) (any, error) {
		meta.Add(slog.Int("email_count", len(args.Emails)))
		meta.Add(slog.Int("phone_count", len(args.Phones)))
		meta.Add(slog.Int("address_count", len(args.Addresses)))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Contacts.CreateContact(ctx, contacts.CreateContactRequest{
			AddressBookPath: args.AddressBookPath,
			GivenName:       args.GivenName,
			FamilyName:      args.FamilyName,
			MiddleName:      args.MiddleName,
			Prefix:          args.Prefix,
			Suffix:          args.Suffix,
			FullName:        args.FullName,
			Nickname:        args.Nickname,
			Organization:    args.Organization,
			Title:           args.Title,
			Emails:          mapLabeledValues(args.Emails),
			Phones:          mapLabeledValues(args.Phones),
			Addresses:       mapPostalAddresses(args.Addresses),
			Birthday:        args.Birthday,
			URLs:            args.URLs,
			Note:            args.Note,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_update_contact",
		Description: "Non-destructively patch an existing iCloud Contact while preserving PHOTO, UID, and Apple X-AB* properties.",
	}, func(ctx context.Context, args updateContactArgs, meta *toolMeta) (any, error) {
		meta.Add(slog.Int("fields_updated", countUpdatedContactFields(args)))

		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		return deps.Contacts.UpdateContact(ctx, contacts.UpdateContactRequest{
			ContactPath:  args.ContactPath,
			GivenName:    args.GivenName,
			FamilyName:   args.FamilyName,
			MiddleName:   args.MiddleName,
			Prefix:       args.Prefix,
			Suffix:       args.Suffix,
			FullName:     args.FullName,
			Nickname:     args.Nickname,
			Organization: args.Organization,
			Title:        args.Title,
			Emails:       mapLabeledValues(args.Emails),
			Phones:       mapLabeledValues(args.Phones),
			Addresses:    mapPostalAddresses(args.Addresses),
			Birthday:     args.Birthday,
			URLs:         args.URLs,
			Note:         args.Note,
		})
	})

	addLoggedTool(srv, deps, &mcp.Tool{
		Name:        "contacts_delete_contact",
		Description: "Delete an iCloud Contact by its CardDAV contact_path.",
	}, func(ctx context.Context, args deleteContactArgs, _ *toolMeta) (any, error) {
		if err := checkWritable(deps.Config); err != nil {
			return nil, err
		}
		ctx, cancel := withOpTimeout(ctx, deps.Config)
		defer cancel()

		if err := deps.Contacts.DeleteContact(ctx, args.ContactPath); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "contact_path": args.ContactPath}, nil
	})
}
