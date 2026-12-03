package bdbatest

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MediaTypeTriage is the media type of a triage of the newer API, and
	// MediaTypeTriageList the one of a list of triages. A request has to name the one
	// of its answer.
	MediaTypeTriage     = "application/vnd.blackduck.sca.triage-1+json"
	MediaTypeTriageList = "application/vnd.blackduck.sca.triage-list-1+json"

	// APIUser is the name of the user the API token belongs to: who a triage that is
	// written through the API is recorded under.
	APIUser = "api@example.com"

	// ScopeProduct is the scope of a triage that is for one product alone, as the
	// format of BDBA itself writes it. The newer API calls it "SCAN".
	ScopeProduct = "R"
)

// What the newer API calls the scopes and the reasons of a triage. A scope has one name
// there; a reason has two: a request names it in words, an answer by the literal the
// format of BDBA itself uses. Three reasons can be listed and not written.
var (
	scopeNames = map[string]string{"CA": "ACCOUNT", "G": "GROUP", ScopeProduct: "SCAN", "FN": "FILENAME", "FH": "FILEHASH"}

	reasonsOfRationales = map[string]string{
		"VENDOR_PATCHED":   "VP",
		"FEATURE_DISABLED": "FD",
		"OTHER":            "OT",
		"COMMENT":          "CO",
		"FALSE_POSITIVE":   "FP",
		"WONT_FIX":         "WF",
		"MITIGATED":        "MI",
	}
)

// RecordedTriage is a triage as the server keeps it.
type RecordedTriage struct {
	// ID is the id of the triage, ProductID the id of the product it was recorded for.
	ID, ProductID int
	// Component and Version name the component, CVE the vulnerability.
	Component, Version, CVE string
	// Triage is what was recorded: the reason literal, the description, the scope
	// and the user.
	Triage
	// Modified is when the triage was last changed.
	Modified time.Time
}

// WithDescriptionLimit makes the server refuse a triage whose description is longer
// than the given number of characters, with 400. By default a description has no
// limit, as the OpenAPI document of BDBA gives it none.
func WithDescriptionLimit(characters int) Option {
	return func(s *Server) { s.descriptionLimit = characters }
}

// WithUnfilteredTriages makes the server list every triage it has, whatever product or
// scope a request asks for: a server whose filters do not do what a client expects of
// them.
func WithUnfilteredTriages() Option {
	return func(s *Server) { s.unfilteredTriages = true }
}

// Triages returns the triages recorded for the vulnerabilities of a product, in the
// order of their ids: those of people ([Server.Triage]) and those written through the
// API.
func (s *Server) Triages(id int) []RecordedTriage {
	s.tb.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mustProduct(id)
	var recorded []RecordedTriage
	for _, listed := range s.allTriages() {
		if listed.product.id == id {
			recorded = append(recorded, RecordedTriage{
				ID: listed.triage.id, ProductID: id, Component: listed.component.Name, Version: listed.component.Version,
				CVE: listed.vulnerability.CVE, Triage: listed.triage.Triage, Modified: listed.triage.modified,
			})
		}
	}
	return recorded
}

// RejectNextTo makes the server answer the next count requests with the given method
// for a path that begins with pathPrefix with the given status and, unless it is
// empty, the given Retry-After header. Other requests are answered as usual.
func (s *Server) RejectNextTo(method, pathPrefix string, count, status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejections, s.rejectMethod, s.rejectPath, s.rejectStatus, s.rejectRetry = count, method, pathPrefix, status, retryAfter
}

// placed is a triage with where it is.
type placed struct {
	product       *product
	component     *component
	vulnerability *vulnerability
	triage        *triage
}

// allTriages returns every triage of the server, in the order of their ids.
func (s *Server) allTriages() []placed {
	var all []placed
	for _, p := range s.products {
		for _, c := range p.components {
			for _, v := range c.vulnerabilities {
				for i := range v.triages {
					all = append(all, placed{product: p, component: c, vulnerability: v, triage: &v.triages[i]})
				}
			}
		}
	}
	slices.SortFunc(all, func(a, b placed) int { return cmp.Compare(a.triage.id, b.triage.id) })
	return all
}

// later returns the time of a change to the triages of a vulnerability: now, and later
// than every triage that is there, whatever the clock says.
func (s *Server) later(v *vulnerability) time.Time {
	at := s.instant()
	for _, existing := range v.triages {
		if !at.After(existing.modified) {
			at = existing.modified.Add(time.Millisecond)
		}
	}
	return at
}

// describeTriage returns a triage as the newer API answers with it. It names no id:
// the id is the end of the link the triage has to itself.
func (s *Server) describeTriage(listed placed) map[string]any {
	described := map[string]any{
		"_type":            "triage",
		"componentName":    listed.component.Name,
		"componentVersion": nil,
		"vulnId":           listed.vulnerability.CVE,
		"scope":            cmp.Or(scopeNames[listed.triage.Scope], listed.triage.Scope),
		"rationale":        listed.triage.Reason,
		"description":      listed.triage.Description,
		"vexJustification": "",
		"group":            nil,
		"product":          nil,
		"fileHash":         "",
		"fileName":         "",
		"user":             map[string]any{"username": listed.triage.By, "href": s.public + "/api-v2/users/7"},
		"configFile":       false,
		"modified":         listed.triage.modified.Format(time.RFC3339Nano),
		"_links": []any{
			map[string]any{"rel": "self", "method": "GET", "href": s.public + "/api-v2/triages/" + strconv.Itoa(listed.triage.id)},
		},
	}
	if listed.component.Version != "" {
		described["componentVersion"] = listed.component.Version
	}
	switch listed.triage.Scope {
	case ScopeProduct:
		described["product"] = map[string]any{
			"id": listed.product.id, "name": listed.product.name,
			"href": s.public + "/api-v2/products/" + strconv.Itoa(listed.product.id),
		}
	case "G":
		described["group"] = map[string]any{"id": listed.product.group, "href": s.public + "/api-v2/groups/" + strconv.Itoa(listed.product.group)}
	case "FN":
		described["fileName"] = listed.product.name
	}
	return described
}

// listTriages serves the triages of the server, page by page. The filters product and
// scope are those a client of a product uses; the others the API has are not served.
func (s *Server) listTriages(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	matching := make([]placed, 0)
	for _, listed := range s.allTriages() {
		if !s.unfilteredTriages {
			if wanted := query.Get("scope"); wanted != "" && wanted != scopeNames[listed.triage.Scope] {
				continue
			}
			// The filter is for triages that are for one product alone.
			if wanted := query.Get("product"); wanted != "" && (listed.triage.Scope != ScopeProduct || wanted != strconv.Itoa(listed.product.id)) {
				continue
			}
			if wanted := query.Get("vulnId"); wanted != "" && wanted != listed.vulnerability.CVE {
				continue
			}
		}
		matching = append(matching, listed)
	}
	// The newest first, as a real server sorts unless it is told otherwise.
	slices.Reverse(matching)

	limit, err := strconv.Atoi(query.Get("_limit"))
	if err != nil || limit < 1 || limit > s.maxPage {
		limit = s.maxPage
	}
	offset, _ := strconv.Atoi(query.Get("_offset"))
	from := min(max(offset, 0), len(matching))
	to := min(from+limit, len(matching))
	items := make([]any, 0, to-from)
	for _, listed := range matching[from:to] {
		items = append(items, s.describeTriage(listed))
	}
	s.writeAs(w, http.StatusOK, MediaTypeTriageList, map[string]any{
		"_collection": map[string]any{
			"_type": "triage", "itemCount": len(matching),
			"pageCount": (len(matching) + limit - 1) / limit, "currentPage": from/limit + 1,
		},
		"_links": []any{map[string]any{"rel": "self", "method": "GET", "href": s.public + r.URL.RequestURI()}},
		"_items": items,
	})
}

// readTriage reads the body of a request that writes a triage, and checks what every
// such request may say: a reason the API takes, and a description within the limit.
func (s *Server) readTriage(w http.ResponseWriter, r *http.Request) (members map[string]any, reason string, ok bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxUpload))
	if err == nil {
		err = json.Unmarshal(body, &members)
	}
	if err != nil || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		s.fail(w, http.StatusBadRequest, "JSON parse error.")
		return nil, "", false
	}
	if given, has := members["rationale"]; has {
		name, _ := given.(string)
		if reason, ok = reasonsOfRationales[name]; !ok {
			s.fail(w, http.StatusBadRequest, fmt.Sprintf("rationale: %q is not a valid choice.", given))
			return nil, "", false
		}
	}
	if description, _ := members["description"].(string); s.descriptionLimit > 0 && utf8.RuneCountInString(description) > s.descriptionLimit {
		s.fail(w, http.StatusBadRequest, fmt.Sprintf("description: Ensure this field has no more than %d characters.", s.descriptionLimit))
		return nil, "", false
	}
	return members, reason, true
}

// createTriage records a triage for a vulnerability of a component of one product. The
// server takes no triage of a wider scope: nothing here writes one.
func (s *Server) createTriage(w http.ResponseWriter, r *http.Request) {
	members, reason, ok := s.readTriage(w, r)
	if !ok {
		return
	}
	for _, required := range []string{"componentName", "componentVersion", "vulnId", "scope", "rationale"} {
		if _, has := members[required]; !has {
			s.fail(w, http.StatusBadRequest, required+": This field is required.")
			return
		}
	}
	if scope, _ := members["scope"].(string); scope != scopeNames[ScopeProduct] {
		s.fail(w, http.StatusBadRequest, fmt.Sprintf("scope: the test server records triages for one product only, not %q.", members["scope"]))
		return
	}
	link, _ := members["product"].(map[string]any)
	id, _ := link["id"].(float64)
	var target *product
	for _, p := range s.products {
		if p.id == int(id) && link != nil {
			target = p
		}
	}
	if target == nil {
		s.fail(w, http.StatusBadRequest, "product: Invalid product.")
		return
	}
	name, _ := members["componentName"].(string)
	version, _ := members["componentVersion"].(string)
	cve, _ := members["vulnId"].(string)
	for _, c := range target.components {
		if c.Name != name || c.Version != version {
			continue
		}
		for _, v := range c.vulnerabilities {
			if v.CVE != cve || cve == "" {
				continue
			}
			description, _ := members["description"].(string)
			s.triageID++
			v.triages = append(v.triages, triage{
				Triage: Triage{Reason: reason, Description: description, Scope: ScopeProduct, By: APIUser},
				id:     s.triageID, modified: s.later(v),
			})
			s.writeAs(w, http.StatusCreated, MediaTypeTriage, s.describeTriage(placed{product: target, component: c, vulnerability: v, triage: &v.triages[len(v.triages)-1]}))
			return
		}
	}
	s.fail(w, http.StatusBadRequest, "The product has no such vulnerability of such a component.")
}

// findTriage returns the triage a request names.
func (s *Server) findTriage(w http.ResponseWriter, r *http.Request) (placed, bool) {
	if id, err := strconv.Atoi(r.PathValue("id")); err == nil {
		for _, listed := range s.allTriages() {
			if listed.triage.id == id {
				return listed, true
			}
		}
	}
	s.fail(w, http.StatusNotFound, "Not found.")
	return placed{}, false
}

// updateTriage changes the reason and the description of a triage, as far as the
// request names them.
func (s *Server) updateTriage(w http.ResponseWriter, r *http.Request) {
	members, reason, ok := s.readTriage(w, r)
	if !ok {
		return
	}
	found, ok := s.findTriage(w, r)
	if !ok {
		return
	}
	if reason != "" {
		found.triage.Reason = reason
		// What the reason is exported as follows the reason again.
		found.triage.State, found.triage.Justification = "", ""
	}
	if description, has := members["description"].(string); has {
		found.triage.Description = description
	}
	found.triage.modified = s.later(found.vulnerability)
	found.triage.By = APIUser
	s.writeAs(w, http.StatusOK, MediaTypeTriage, s.describeTriage(found))
}

// deleteTriage removes a triage.
func (s *Server) deleteTriage(w http.ResponseWriter, r *http.Request) {
	found, ok := s.findTriage(w, r)
	if !ok {
		return
	}
	id := found.triage.id
	found.vulnerability.triages = slices.DeleteFunc(found.vulnerability.triages, func(t triage) bool { return t.id == id })
	w.WriteHeader(http.StatusNoContent)
}
