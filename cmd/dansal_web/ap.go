package main

var APContext = []any{
	"https://www.w3.org/ns/activitystreams",
	"https://w3id.org/security/v1",
	map[string]any{
		"toot":                      "http://joinmastodon.org/ns#",
		"sc":                        "http://schema.org#",
		"discoverable":              "toot:discoverable",
		"indexable":                 "toot:indexable",
		"manuallyApprovesFollowers": "as:manuallyApprovesFollowers",
		"PostalAddress":             "sc:PostalAddress",
		"streetAddress":             "sc:streetAddress",
		"postalCode":                "sc:postalCode",
		"addressLocality":           "sc:addressLocality",
		"addressRegion":             "sc:addressRegion",
		"addressCountry":            "sc:addressCountry",
		"Hashtag":                   "as:Hashtag",
		// #2258: profile fields, the terms Mastodon uses.
		"PropertyValue": "sc:PropertyValue",
		"value":         "sc:value",
	},
}

type PublicKey struct {
	ID           string `json:"id"`
	Owner        string `json:"owner"`
	PublicKeyPem string `json:"publicKeyPem"`
}

type APEndpoints struct {
	SharedInbox string `json:"sharedInbox"`
	Tags        string `json:"tags,omitempty"` // URL of tag catalog OrderedCollection (#958)
}

type Actor struct {
	Context                   any          `json:"@context"`
	Type                      string       `json:"type"`
	ID                        string       `json:"id"`
	Name                      string       `json:"name"`
	Summary                   string       `json:"summary,omitempty"`
	URL                       string       `json:"url,omitempty"`
	PreferredUsername         string       `json:"preferredUsername"`
	Inbox                     string       `json:"inbox"`
	Outbox                    string       `json:"outbox"`
	Followers                 string       `json:"followers"`
	Following                 string       `json:"following,omitempty"` // #2024: org actors
	ManuallyApprovesFollowers bool         `json:"manuallyApprovesFollowers"`
	Discoverable              bool         `json:"discoverable"`
	Indexable                 bool         `json:"indexable"`
	Endpoints                 *APEndpoints `json:"endpoints,omitempty"`
	AlsoKnownAs               []string     `json:"alsoKnownAs,omitempty"`
	Icon                      *APDocument  `json:"icon,omitempty"`
	Image                     *APDocument  `json:"image,omitempty"`
	PublicKey                 PublicKey    `json:"publicKey"`
	// #2258: org links as profile fields, and when the org was created.
	Attachment []APPropertyValue `json:"attachment,omitempty"`
	Published  string            `json:"published,omitempty"`
}

type Activity struct {
	Context any      `json:"@context,omitempty"`
	Type    string   `json:"type"`
	ID      string   `json:"id"`
	Actor   string   `json:"actor"`
	Object  any      `json:"object"`
	Target  string   `json:"target,omitempty"`
	To      []string `json:"to,omitempty"`
	CC      []string `json:"cc,omitempty"`
}

type APPostalAddress struct {
	Type            string `json:"type"`
	StreetAddress   string `json:"streetAddress,omitempty"`
	PostalCode      string `json:"postalCode,omitempty"`
	AddressLocality string `json:"addressLocality,omitempty"`
	AddressCountry  string `json:"addressCountry,omitempty"`
}

type APPlace struct {
	Type      string           `json:"type"`
	Name      string           `json:"name"`
	Latitude  *float64         `json:"latitude,omitempty"`
	Longitude *float64         `json:"longitude,omitempty"`
	Address   *APPostalAddress `json:"address,omitempty"`
}

type APHashtag struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Href string `json:"href"`
}

type APDocument struct {
	Type      string `json:"type"`
	MediaType string `json:"mediaType"`
	URL       string `json:"url"`
	Name      string `json:"name,omitempty"`
}

// APTombstone is the ActivityStreams replacement object for a Delete
// activity. The spec and most AP implementations (Misskey, Pleroma) require
// the deleted object to be wrapped this way rather than sent as a bare URI
// string (issue #1059).
type APTombstone struct {
	Context any    `json:"@context,omitempty"`
	Type    string `json:"type"`
	ID      string `json:"id"`
}

type APEvent struct {
	Context      any               `json:"@context,omitempty"`
	Type         string            `json:"type"`
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	NameMap      map[string]string `json:"nameMap,omitempty"` // #2257
	Content      string            `json:"content,omitempty"`
	ContentMap   map[string]string `json:"contentMap,omitempty"` // #2257
	MediaType    string            `json:"mediaType,omitempty"`
	StartTime    string            `json:"startTime,omitempty"`
	EndTime      string            `json:"endTime,omitempty"`
	Published    string            `json:"published,omitempty"`
	Updated      string            `json:"updated,omitempty"`
	AttributedTo string            `json:"attributedTo,omitempty"`
	Organizer    any               `json:"organizer,omitempty"`
	To           []string          `json:"to,omitempty"`
	CC           []string          `json:"cc,omitempty"`
	// Location is a *APPlace, an *APVirtualLocation (online event) or a
	// []any of both (hybrid event, #2044).
	Location any `json:"location,omitempty"`
	// EventAttendanceMode (#2044): schema.org's attendance mode, set for
	// online and hybrid events only (in person stays the unmarked default).
	EventAttendanceMode string      `json:"eventAttendanceMode,omitempty"`
	URL                 string      `json:"url,omitempty"`
	Tag                 []APHashtag `json:"tag,omitempty"`
	// Attachment holds APDocument (image), APLink (FEP-0ea0 payment link)
	// and APPropertyValue (Mobilizon metadata) entries.
	Attachment []any `json:"attachment,omitempty"`

	// #2022: what event platforms (Gancio, Mobilizon, Pavillion) read.
	Timezone            string `json:"timezone,omitempty"` // IANA zone (FEP-8a8e)
	Offers              any    `json:"offers,omitempty"`   // schema.org Offer / AggregateOffer
	IsAccessibleForFree *bool  `json:"isAccessibleForFree,omitempty"`
	// Mobilizon: dansal events are joined elsewhere, never on the
	// receiving server.
	JoinMode                 string `json:"joinMode,omitempty"`
	ExternalParticipationURL string `json:"externalParticipationUrl,omitempty"`
	ICalStatus               string `json:"ical:status,omitempty"` // CONFIRMED / CANCELLED
	Category                 string `json:"category,omitempty"`
	IsOnline                 bool   `json:"isOnline,omitempty"`
	Draft                    bool   `json:"draft"`
	CommentsEnabled          bool   `json:"commentsEnabled"`
	RepliesModerationOption  string `json:"repliesModerationOption,omitempty"`
}

// APLink is a typed link attachment, e.g. FEP-0ea0's payment link.
type APLink struct {
	Type      string `json:"type"`
	Rel       string `json:"rel,omitempty"`
	Href      string `json:"href"`
	MediaType string `json:"mediaType,omitempty"`
	Name      string `json:"name,omitempty"`
}

// APPropertyValue is a schema.org PropertyValue attachment, how Mobilizon
// carries event metadata (mz:ticket:external_url, mz:accessibility:*).
type APPropertyValue struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// APVirtualLocation is an online event's location (#2044), the shape
// FEP-8a8e suggests and Gancio/Mobilizon read: a schema.org VirtualLocation
// with the link.
type APVirtualLocation struct {
	Type string `json:"type"`
	URL  string `json:"url,omitempty"`
}

type APNote struct {
	Context      any               `json:"@context,omitempty"`
	Type         string            `json:"type"`
	ID           string            `json:"id"`
	AttributedTo string            `json:"attributedTo"`
	Content      string            `json:"content"`
	ContentMap   map[string]string `json:"contentMap,omitempty"` // #2257
	Published    string            `json:"published"`
	Updated      string            `json:"updated,omitempty"`
	To           []string          `json:"to"`
	CC           []string          `json:"cc"`
	URL          string            `json:"url,omitempty"`
	Tag          []APHashtag       `json:"tag,omitempty"`
	Attachment   []APDocument      `json:"attachment,omitempty"`
	// Location (#2265): the venue as a Place, as on the Event object. Absent
	// for online-only events.
	Location *APPlace `json:"location,omitempty"`
}

type OrderedCollection struct {
	Context    any      `json:"@context"`
	Type       string   `json:"type"`
	ID         string   `json:"id"`
	TotalItems int      `json:"totalItems"`
	First      string   `json:"first,omitempty"`
	Items      []string `json:"orderedItems,omitempty"`
}

type OrderedCollectionPage struct {
	Context      any    `json:"@context"`
	Type         string `json:"type"`
	ID           string `json:"id"`
	PartOf       string `json:"partOf"`
	TotalItems   int    `json:"totalItems"`
	OrderedItems []any  `json:"orderedItems"`
	Next         string `json:"next,omitempty"`
	Prev         string `json:"prev,omitempty"`
}

type WebFingerLink struct {
	Rel  string `json:"rel"`
	Type string `json:"type,omitempty"`
	Href string `json:"href,omitempty"`
}

type WebFinger struct {
	Subject string          `json:"subject"`
	Aliases []string        `json:"aliases,omitempty"`
	Links   []WebFingerLink `json:"links"`
}

// NodeInfoSoftware: repository and homepage exist only in schema 2.1; the
// 2.0 document must leave them empty (#2017: 2.0 forbids extra keys).
type NodeInfoSoftware struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Repository string `json:"repository,omitempty"`
	Homepage   string `json:"homepage,omitempty"`
}

// NodeInfoServices is required by both schemas (#2017). Outbound lists the
// feed formats the calendar is published in (#2247: Atom per tag, RSS);
// inbound stays empty — feed import fills the calendar, it does not show a
// third-party timeline next to the local one.
type NodeInfoServices struct {
	Inbound  []string `json:"inbound"`
	Outbound []string `json:"outbound"`
}

type NodeInfoUsage struct {
	Users struct {
		Total          int `json:"total"`
		ActiveMonth    int `json:"activeMonth"`    // #2017: always sent; 0 is a real value
		ActiveHalfyear int `json:"activeHalfyear"` // #2017
	} `json:"users"`
	LocalPosts    int `json:"localPosts"`
	LocalComments int `json:"localComments"`
}

type NodeInfoMaintainer struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

type NodeInfoMetadata struct {
	NodeName        string              `json:"nodeName,omitempty"` // #2246
	NodeDescription string              `json:"nodeDescription,omitempty"`
	Maintainer      *NodeInfoMaintainer `json:"maintainer,omitempty"`
}

type NodeInfo struct {
	Version           string            `json:"version"`
	Software          NodeInfoSoftware  `json:"software"`
	Protocols         []string          `json:"protocols"`
	Services          NodeInfoServices  `json:"services"`
	Usage             NodeInfoUsage     `json:"usage"`
	OpenRegistrations bool              `json:"openRegistrations"`
	Metadata          *NodeInfoMetadata `json:"metadata"` // required by both schemas (#2017): never nil, {} when nothing is configured
}
