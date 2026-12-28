package carddav

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/emersion/go-vcard"

	"github.com/develonrails/carbonate/internal/contacts"
)

// syncRequest is a sync-collection report (RFC 6578), which go-webdav does not
// know.
type syncRequest struct {
	XMLName xml.Name `xml:"DAV: sync-collection"`
	Token   string   `xml:"DAV: sync-token"`
	Prop    struct {
		// Data is there when the client wants the contacts themselves, and not
		// only their ETags.
		Data *struct{} `xml:"urn:ietf:params:xml:ns:carddav address-data"`
	} `xml:"DAV: prop"`
}

// serveSync tells a client what changed in the address book since it last
// asked, reporting whether that was the question.
func (b *Backend) serveSync(w http.ResponseWriter, r *http.Request) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return false
	}

	// Any other report is for go-webdav, which has yet to read it.
	r.Body = io.NopCloser(bytes.NewReader(body))

	var request syncRequest
	if xml.Unmarshal(body, &request) != nil || path.Clean(r.URL.Path) != path.Clean(bookPath) {
		return false
	}

	answer, status, err := b.sync(r.Context(), strings.TrimSpace(request.Token), request.Prop.Data != nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return true
	}

	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(status)
	io.WriteString(w, answer)

	return true
}

const xmlHeader = `<?xml version="1.0" encoding="UTF-8"?>`

func (b *Backend) sync(ctx context.Context, token string, withData bool) (answer string, status int, err error) {
	b.journal.mu.Lock()
	defer b.journal.mu.Unlock()

	all, err := b.catchUp(ctx)
	if err != nil {
		return "", 0, err
	}

	changed, gone, ok := b.journal.since(token)
	if !ok {
		// The client then starts over without a token.
		return xmlHeader + `<error xmlns="DAV:"><valid-sync-token/></error>`, http.StatusForbidden, nil
	}

	var out strings.Builder

	out.WriteString(xmlHeader + `<multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">`)

	for _, p := range changed {
		fmt.Fprintf(&out, `<response><href>%s</href><propstat><prop><getetag>%s</getetag>`, html.EscapeString(p), html.EscapeString(`"`+etag(all[p])+`"`))

		if withData {
			var card strings.Builder
			if err := vcard.NewEncoder(&card).Encode(object(all[p]).Card); err != nil {
				return "", 0, fmt.Errorf("rendering a contact: %w", err)
			}

			fmt.Fprintf(&out, `<C:address-data>%s</C:address-data>`, html.EscapeString(card.String()))
		}

		out.WriteString(`</prop><status>HTTP/1.1 200 OK</status></propstat></response>`)
	}

	for _, p := range gone {
		fmt.Fprintf(&out, `<response><href>%s</href><status>HTTP/1.1 404 Not Found</status></response>`, html.EscapeString(p))
	}

	fmt.Fprintf(&out, `<sync-token>%s</sync-token></multistatus>`, html.EscapeString(b.journal.token()))

	return out.String(), http.StatusMultiStatus, nil
}

// syncToken returns the token of the address book as it is now.
//
// Contacts on macOS does not begin with an empty report, as others do. It lists
// the address book, and asks for a report the next time only if it was given a
// token to begin from.
func (b *Backend) syncToken(ctx context.Context, p string) (string, error) {
	if path.Clean(p) != path.Clean(bookPath) {
		return "", nil
	}

	b.journal.mu.Lock()
	defer b.journal.mu.Unlock()

	if _, err := b.catchUp(ctx); err != nil {
		return "", err
	}

	return b.journal.token(), nil
}

// catchUp brings the journal up to date and returns the contacts by path. The
// caller holds b.journal.mu from before the contacts are fetched: a list that
// was fetched before another one, but compared after it, would undo what that
// one found.
func (b *Backend) catchUp(ctx context.Context) (map[string]contacts.Contact, error) {
	all, err := b.list(ctx)
	if err != nil {
		return nil, err
	}

	byPath, etags := make(map[string]contacts.Contact, len(all)), make(map[string]string, len(all))
	for _, c := range all {
		p := objectPath(c.UID)
		byPath[p], etags[p] = c, etag(c)
	}

	if err := b.journal.update(etags, b.renamed()); err != nil {
		b.report(err)
	}

	return byPath, nil
}

// renamed returns the paths clients saved contacts at that are served at
// another one, which is made from the UID. A client is told that the one it
// chose is gone, as it is also told of the contact at the other.
func (b *Backend) renamed() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()

	var out []string

	for p, uid := range b.names {
		if p != objectPath(uid) {
			out = append(out, p)
		}
	}

	return out
}
