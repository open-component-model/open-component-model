package blackducktest

import (
	"encoding/json/v2"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The remediation statuses the server knows: those every version has, and those that
// came with 2025.1.0.
var (
	statuses     = []string{"DUPLICATE", "IGNORED", "MITIGATED", "NEEDS_REVIEW", "NEW", "PATCHED", "REMEDIATION_COMPLETE", "REMEDIATION_REQUIRED"}
	statuses2025 = []string{"AFFECTED", "NOT_AFFECTED", "UNDER_INVESTIGATION"}

	// justifications are the justifications a status needs one of. A status that is not
	// named here takes none.
	justifications = map[string][]string{
		"NOT_AFFECTED": {"NO_COMPONENT", "NO_CODE", "NOT_CONTROLLED", "NOT_EXECUTED", "ALREADY_MITIGATED"},
		"AFFECTED":     {"MITIGATION", "NO_FIX_PLANNED", "NONE_AVAILABLE", "VENDOR_FIX", "WORKAROUND"},
	}
)

// Update is one remediation the server was asked to set through its REST API.
type Update struct {
	// Project and Version name the project version, Component, ComponentVersion and ID
	// the vulnerable component.
	Project, Version                string
	Component, ComponentVersion, ID string
	// Status, Comment and Justification are what the request asked for.
	Status, Comment, Justification string
	// ContentType is the media type the request was sent in.
	ContentType string
	// Refused is why the server did not take the update, "" when it took it.
	Refused string
}

// Updates returns the remediations the server was asked to set through its REST API, in
// the order of the requests, refused ones included.
func (s *Server) Updates() []Update {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.updates)
}

// since reports whether the server is at least of the given version.
func (s *Server) since(year, release, patch int) bool {
	parts := strings.SplitN(s.version, ".", 3)
	numbers := [3]int{}
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		numbers[i] = number
	}
	return slices.Compare(numbers[:], []int{year, release, patch}) >= 0
}

// change sets the remediation of an entry the way a change through the server does: it
// is updated now, by the given user, and a change is later than what it changes,
// whatever the clock says.
func (s *Server) change(e *entry, status, comment, justification, by string) {
	e.status, e.comment, e.justification = status, comment, justification
	at := s.instant()
	if !at.After(e.updatedAt) {
		at = e.updatedAt.Add(time.Millisecond)
	}
	e.updatedAt, e.updatedBy = at, by
}

// updateRemediation serves the update of a remediation: the status, the comment and,
// for the statuses that need one, the justification are replaced; who and when is the
// user of the API token, now. As after a change by a person, no notification follows.
func (s *Server) updateRemediation(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, maxUpload))
	v := s.findVersion(w, r)
	if v == nil {
		return
	}
	var found *entry
	for _, e := range v.entries {
		if e.componentID == r.PathValue("component") && e.componentVersionID == r.PathValue("componentVersion") &&
			e.originID == r.PathValue("origin") && e.ID == r.PathValue("vulnerability") {
			found = e
		}
	}
	if found == nil {
		s.fail(w, http.StatusNotFound, mediaTypeJSON, "{core.rest.not_found}", "the version has no such vulnerable component")
		return
	}

	var asked struct {
		Status        string `json:"remediationStatus"`
		Comment       string `json:"comment"`
		Justification string `json:"remediationJustification"`
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	update := Update{
		Project: v.project.name, Version: v.name,
		Component: found.Component, ComponentVersion: found.Version, ID: found.ID,
		ContentType: contentType,
	}
	refuse := func(status int, code, message string) {
		update.Refused = message
		s.updates = append(s.updates, update)
		s.fail(w, status, mediaTypeJSON, code, message)
	}
	if contentType != mediaTypeJSON && contentType != MediaTypeBOM {
		refuse(http.StatusUnsupportedMediaType, "{core.rest.unsupported_media_type}", "a remediation is updated as "+mediaTypeJSON+" or "+MediaTypeBOM)
		return
	}
	if err := json.Unmarshal(body, &asked); err != nil {
		refuse(http.StatusBadRequest, "{core.rest.invalid}", "the remediation cannot be read: "+err.Error())
		return
	}
	update.Status, update.Comment, update.Justification = asked.Status, asked.Comment, asked.Justification

	known := slices.Contains(statuses, asked.Status) || (s.since(2025, 1, 0) && slices.Contains(statuses2025, asked.Status))
	needed, justified := justifications[asked.Status]
	switch {
	case !known:
		refuse(http.StatusBadRequest, "{core.rest.invalid}", "remediationStatus "+strconv.Quote(asked.Status)+" is none this server knows")
	case justified && !slices.Contains(needed, asked.Justification):
		refuse(http.StatusBadRequest, "{core.rest.invalid}", "the status "+asked.Status+" needs a remediationJustification, one of "+strings.Join(needed, ", "))
	case !justified && asked.Justification != "":
		refuse(http.StatusBadRequest, "{core.rest.invalid}", "the status "+asked.Status+" takes no remediationJustification")
	case s.commentLimit > 0 && utf8.RuneCountInString(asked.Comment) > s.commentLimit:
		refuse(http.StatusBadRequest, "{core.rest.invalid}", "the comment is longer than "+strconv.Itoa(s.commentLimit)+" characters")
	default:
		s.updates = append(s.updates, update)
		s.change(found, asked.Status, asked.Comment, asked.Justification, s.user)
		w.WriteHeader(http.StatusAccepted)
	}
}
