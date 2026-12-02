package importer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// skipLogLimit is how many rows are logged per reason they were left out for; the rest
// is only counted.
const skipLogLimit = 20

// skipLog logs the rows that are left out, a bounded number per reason.
type skipLog struct {
	logged map[string]int
}

func (l *skipLog) skipped(datatype, id, reason string, detail error) {
	if l.logged == nil {
		l.logged = map[string]int{}
	}
	key := datatype + "\x1f" + reason
	l.logged[key]++
	switch n := l.logged[key]; {
	case n <= skipLogLimit:
		slog.Warn("legacy import: row is left out", "type", datatype, "id", id, "reason", reason, "detail", detail)
	case n == skipLogLimit+1:
		slog.Warn("legacy import: further rows left out for this reason are only counted", "type", datatype, "reason", reason)
	}
}

// selectionOf returns the part of the table a pass reads.
func selectionOf(pass string) (selection, error) {
	switch pass {
	case passRescorings:
		return selectRescorings, nil
	case passScanInfos:
		return selectScanInfos, nil
	case passEntries:
		return selectOthers, nil
	default:
		return "", fmt.Errorf("the position of the import names the unknown pass %q", pass)
	}
}

// after returns the position after a pass.
func (c *cursor) after() {
	switch c.Pass {
	case passRescorings:
		c.Pass, c.LastID = passScanInfos, ""
	case passScanInfos:
		c.Pass, c.LastID = passEntries, ""
	default:
		*c = cursor{Phase: PhaseReassess, Counts: c.Counts}
	}
}

// scanInfo is scan information of the legacy table with the row it comes from.
type scanInfo struct {
	legacymodel.ScanInfo
	id string
}

// batch is what the rows of one batch are, as far as that can be said without the
// database of the service.
type batch struct {
	// rows is the number of rows read, lastID the primary key of the last of them.
	rows   int
	lastID string
	// counts has every row, and what mapping alone leaves out.
	counts     Counts
	rescorings []legacymodel.Rescoring
	scans      []scanInfo
	findings   []legacymodel.Finding
	metadata   []store.LegacyMetadata
}

// mapEntries says what the rows of a batch are. It is the same for an import and a dry
// run.
func (r *run) mapEntries(entries []legacymodel.Entry) *batch {
	b := &batch{rows: len(entries)}
	skip := func(e *legacymodel.Entry, datatype string, err error) {
		reason, detail := err.Error(), error(nil)
		if s, ok := legacymodel.AsSkipError(err); ok {
			reason, detail = s.Reason, s.Detail
		}
		b.counts.skip(datatype, reason)
		r.skips.skipped(datatype, e.ID, reason, detail)
	}
	for i := range entries {
		e := &entries[i]
		b.lastID = e.ID
		datatype := e.Type
		if datatype == "" {
			datatype = "(none)"
		}
		b.counts.row(datatype)
		switch {
		case e.Type == "":
			b.counts.skip(datatype, ReasonNoType)
		case e.Type == legacymodel.TypeComplianceSnapshots:
			// Snapshots are working data of odg-core's issue replicator; the service
			// keeps history in events.
			b.counts.skip(datatype, ReasonNotImported)
		case e.Type == legacymodel.TypeRescoring:
			rescoring, err := e.Rescoring()
			if err != nil {
				skip(e, datatype, err)
				continue
			}
			b.rescorings = append(b.rescorings, rescoring)
		case e.Type == legacymodel.TypeArtefactScanInfo:
			info, err := e.ScanInfo()
			if err != nil {
				skip(e, datatype, err)
				continue
			}
			b.scans = append(b.scans, scanInfo{ScanInfo: info, id: e.ID})
		case legacymodel.IsFinding(e.Type):
			finding, err := e.Finding()
			if err != nil {
				skip(e, datatype, err)
				continue
			}
			b.findings = append(b.findings, finding)
			b.counts.imported(datatype)
		default:
			entry, err := legacyMetadata(e)
			if err != nil {
				skip(e, datatype, err)
				continue
			}
			b.metadata = append(b.metadata, entry)
			b.counts.imported(datatype)
		}
	}
	return b
}

// legacyMetadata maps a row of a datatype the service has no table for: it is kept as
// it is.
func legacyMetadata(e *legacymodel.Entry) (store.LegacyMetadata, error) {
	if err := e.Storable(); err != nil {
		return store.LegacyMetadata{}, err
	}
	id, err := e.MetadataID()
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	extra, err := e.ExtraID()
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	artefact, err := e.Artefact()
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	return store.LegacyMetadata{
		ID:               id,
		Type:             e.Type,
		Datasource:       e.Datasource,
		ComponentName:    e.ComponentName,
		ComponentVersion: e.ComponentVersion,
		ArtefactKind:     e.ArtefactKind,
		ArtefactName:     e.ArtefactName,
		ArtefactVersion:  e.ArtefactVersion,
		ArtefactType:     e.ArtefactType,
		ExtraIdentityKey: scan.NormaliseExtraIdentity(extra, false),
		ReferencedType:   e.ReferencedType,
		Artefact:         artefact,
		Meta:             e.Meta,
		Data:             e.Data,
	}, nil
}

// rows is the phase that reads the legacy table and stores what its rows are, in three
// passes: the rescorings, the scan information, everything else. Each pass reads its
// rows in the order of the primary key, a batch at a time, and each batch is one
// transaction.
//
// The order of the passes is the order of the locks the store prescribes for a
// transaction. A batch of rescorings holds the triage lock exclusively and no artifact;
// a batch of scan information locks artifacts one after the other, in the order of their
// ids; a batch of findings locks its artifacts at once, in that order, and then the
// triage lock shared. And the findings arrive when the rescorings are there: their first
// assessment is already the one that holds.
func (r *run) rows(ctx context.Context) error {
	for r.cur.Phase == PhaseRows {
		if err := ctx.Err(); err != nil {
			return err
		}
		pass := r.cur.Pass
		which, err := selectionOf(pass)
		if err != nil {
			return err
		}
		if pass == passRescorings && r.known == nil {
			if r.known, err = knownDecisions(ctx, r.o.Store); err != nil {
				return err
			}
		}
		entries, err := r.o.Source.entries(ctx, which, r.cur.LastID, r.o.BatchSize)
		if err != nil {
			return err
		}
		b := r.mapEntries(entries)

		var created []decisionKey
		err = r.commit(ctx, func(tx *store.Tx, next *cursor) (int64, int64, error) {
			next.Counts = merged(next.Counts, &b.counts)
			var err error
			switch pass {
			case passRescorings:
				created, err = r.writeRescorings(ctx, tx.Queries, b, &next.Counts)
			case passScanInfos:
				err = r.writeScanInfos(ctx, tx.Queries, b, &next.Counts)
			default:
				err = r.writeEntries(ctx, tx.Queries, b, &next.Counts)
			}
			if err != nil {
				return 0, 0, err
			}
			if b.rows > 0 {
				next.LastID = b.lastID
			}
			if b.rows < r.o.BatchSize {
				next.after()
			}
			return int64(b.rows), 0, nil
		})
		if err != nil {
			return err
		}
		for _, key := range created {
			r.known[key] = struct{}{}
		}
	}
	return nil
}

// merged returns the counts with those of a batch added.
func merged(counts Counts, add *Counts) Counts {
	for datatype, count := range add.Types {
		into := counts.of(datatype)
		into.Rows += count.Rows
		into.Imported += count.Imported
		for reason, n := range count.Skipped {
			if into.Skipped == nil {
				into.Skipped = map[string]int64{}
			}
			into.Skipped[reason] += n
		}
	}
	return counts
}

// decisionKey identifies what a rescoring says: two rescorings with the same key are
// duplicates of each other.
type decisionKey [sha256.Size]byte

// decision is what the key of a rescoring is made of.
type decision struct {
	Tenant                string                `json:"tenant"`
	FindingType           scan.FindingType      `json:"finding_type"`
	SubjectKey            string                `json:"subject_key"`
	SubjectIDs            []string              `json:"subject_ids"`
	Scope                 triage.RescoringScope `json:"scope"`
	Severity              string                `json:"severity"`
	Comment               string                `json:"comment"`
	AllowedProcessingTime *int64                `json:"allowed_processing_time_seconds"`
	DueDate               string                `json:"due_date"`
	CreatedAt             string                `json:"created_at"`
}

// keyOf returns the key of a rescoring of a tenant: finding type, subject (the key and
// the ids, whatever their order), scope with the coordinates it binds, severity,
// comment, allowed processing time, due date and the instant it was made, to the
// microsecond the database keeps.
func keyOf(tenant string, rescoring *triage.Rescoring) (decisionKey, error) {
	d := decision{
		Tenant:      tenant,
		FindingType: rescoring.FindingType,
		SubjectIDs:  slices.Sorted(slices.Values(rescoring.Subject.IDs)),
		Scope:       rescoring.Scope,
		Severity:    rescoring.Severity,
		Comment:     rescoring.Comment,
		CreatedAt:   rescoring.CreatedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
	}
	if len(rescoring.Subject.Keys) > 0 {
		d.SubjectKey = rescoring.Subject.Keys[0]
	}
	if rescoring.AllowedProcessingTime != nil {
		seconds := int64(*rescoring.AllowedProcessingTime / time.Second)
		d.AllowedProcessingTime = &seconds
	}
	if rescoring.DueDate != nil {
		d.DueDate = rescoring.DueDate.UTC().Format(time.DateOnly)
	}
	document, err := json.Marshal(d, ocmruntime.JSONOptions)
	if err != nil {
		return decisionKey{}, err
	}
	return sha256.Sum256(document), nil
}

// knownDecisions returns the keys of the rescorings the service holds, the revoked ones
// included: a decision that was taken back is not brought back by importing it again.
func knownDecisions(ctx context.Context, q *store.Store) (map[decisionKey]struct{}, error) {
	known := map[decisionKey]struct{}{}
	page := store.Page{Size: store.MaxPageSize}
	for {
		rescorings, next, err := q.ListRescorings(ctx, store.RescoringFilter{Visible: store.AllTenants(), IncludeRevoked: true}, page)
		if err != nil {
			return nil, err
		}
		for i := range rescorings {
			key, err := keyOf(rescorings[i].Tenant, &rescorings[i].Rescoring)
			if err != nil {
				return nil, err
			}
			known[key] = struct{}{}
		}
		if next == "" {
			return known, nil
		}
		page.Token = next
	}
}

// writeRescorings stores the rescorings of a batch that say something no rescoring of
// the service says yet, and returns their keys. They belong to no tenant, as everything
// odg-core held, and keep the instant they were made and their author.
func (r *run) writeRescorings(ctx context.Context, q store.Queries, b *batch, counts *Counts) ([]decisionKey, error) {
	var created []decisionKey
	inBatch := map[decisionKey]struct{}{}
	for i := range b.rescorings {
		rescoring := &b.rescorings[i]
		legacy := rescoring.Decision()
		key, err := keyOf("", &legacy)
		if err != nil {
			return nil, err
		}
		_, known := r.known[key]
		_, repeated := inBatch[key]
		if known || repeated {
			counts.skip(legacymodel.TypeRescoring, ReasonDuplicate)
			continue
		}
		inBatch[key] = struct{}{}
		created = append(created, key)
		counts.imported(legacymodel.TypeRescoring)
		if rescoring.Widened {
			counts.note(legacymodel.TypeRescoring, NoteWidened)
		}
		if r.o.DryRun {
			continue
		}
		if _, err := q.CreateRescoring(ctx, store.NewRescoring{
			FindingType:           rescoring.FindingType,
			Selector:              rescoring.Selector,
			Scope:                 rescoring.Scope,
			ExtraIdentity:         rescoring.ExtraIdentity,
			Severity:              rescoring.Severity,
			Comment:               rescoring.Comment,
			AllowedProcessingTime: rescoring.AllowedProcessingTime,
			DueDate:               rescoring.DueDate,
			MatchingRules:         rescoring.MatchingRules,
			Author:                rescoring.Author,
			CreatedAt:             rescoring.CreatedAt,
		}); err != nil {
			return nil, fmt.Errorf("legacy rescoring %s: %w", rescoring.LegacyID, err)
		}
	}
	return created, nil
}

// identity is the identity of a usage as one text: what orders usages and tells them
// apart within a batch.
func identity(r scan.Resource) string {
	return strings.Join([]string{
		r.ComponentName, r.ComponentVersion, r.EffectiveKind(), r.Name, r.Type, r.Version,
		scan.NormaliseExtraIdentity(r.ExtraIdentity, false),
	}, "\x1f")
}

// upsertResources records the usages of a batch as imported ones and returns what each
// is linked to, by identity. The usages are written in the order of their identities:
// the stable order the store asks of a transaction that writes several.
func upsertResources(ctx context.Context, q store.Queries, resources map[string]scan.Resource) (map[string]store.ResourceRef, error) {
	refs := make(map[string]store.ResourceRef, len(resources))
	for _, key := range slices.Sorted(maps.Keys(resources)) {
		ref, err := q.UpsertUploadResource(ctx, "", resources[key], store.OriginImport)
		if err != nil {
			return nil, err
		}
		if ref.ArtifactID == nil {
			return nil, fmt.Errorf("resource %d has no artifact after it was imported", ref.ID)
		}
		refs[key] = ref
	}
	return refs, nil
}

// lookupArtifact returns the artifact a usage is linked to, nil when the service does
// not know the usage. It is what a dry run does where an import records the usage.
func lookupArtifact(ctx context.Context, q store.Queries, resource scan.Resource) (*int64, error) {
	extra := scan.NormaliseExtraIdentity(resource.ExtraIdentity, false)
	page := store.Page{Size: store.MaxPageSize}
	for {
		found, next, err := q.ListResources(ctx, store.ResourceFilter{
			Visible: store.AllTenants(), ComponentName: resource.ComponentName, ComponentVersion: resource.ComponentVersion,
			Kind: resource.EffectiveKind(), Name: resource.Name, Type: resource.Type, Version: resource.Version,
			ExtraIdentityKey: &extra,
		}, page)
		if err != nil {
			return nil, err
		}
		for i := range found {
			// An empty coordinate does not restrict the list: compare it here.
			if identity(found[i].Resource.Resource) == identity(resource) {
				return found[i].ArtifactID, nil
			}
		}
		if next == "" {
			return nil, nil
		}
		page.Token = next
	}
}

// scanned is an artifact and a scanner.
type scanned struct {
	artifact int64
	scanner  string
}

// writeScanInfos records the scan information of a batch in the scan history, each as a
// succeeded scan of kind "upload" at the time the scanner looked, and makes it the scan
// state of the artifact with that scanner.
//
// Scan information that is not newer than the scan state the artifact has with the
// scanner is left out: it is recorded already, or a later scan is. That is what makes
// importing a row again change nothing.
func (r *run) writeScanInfos(ctx context.Context, q store.Queries, b *batch, counts *Counts) error {
	if len(b.scans) == 0 {
		return nil
	}
	resources := map[string]scan.Resource{}
	for i := range b.scans {
		resources[identity(b.scans[i].Resource)] = b.scans[i].Resource
	}
	artifacts := make(map[string]int64, len(resources))
	if r.o.DryRun {
		// A usage the service does not know has no artifact yet: it gets a number of
		// its own, below those of the artifacts there are.
		var unknown int64
		for _, key := range slices.Sorted(maps.Keys(resources)) {
			artifact, err := lookupArtifact(ctx, q, resources[key])
			if err != nil {
				return err
			}
			if artifact == nil {
				unknown--
				artifact = &unknown
			}
			artifacts[key] = *artifact
		}
	} else {
		refs, err := upsertResources(ctx, q, resources)
		if err != nil {
			return err
		}
		for key, ref := range refs {
			artifacts[key] = *ref.ArtifactID
		}
	}

	var ids []int64
	for _, artifact := range artifacts {
		if artifact > 0 {
			ids = append(ids, artifact)
		}
	}
	slices.Sort(ids)
	states, err := q.ArtifactScans(ctx, slices.Compact(ids))
	if err != nil {
		return err
	}
	last := make(map[scanned]time.Time, len(states))
	for i := range states {
		last[scanned{states[i].ArtifactID, states[i].Scanner}] = states[i].FinishedAt
	}

	// In the order of the artifacts, which is the order their locks are taken in, and
	// for one artifact in the order of the rows.
	type record struct {
		info     *scanInfo
		artifact int64
	}
	records := make([]record, len(b.scans))
	for i := range b.scans {
		records[i] = record{info: &b.scans[i], artifact: artifacts[identity(b.scans[i].Resource)]}
	}
	slices.SortStableFunc(records, func(a, b record) int { return cmp.Compare(a.artifact, b.artifact) })
	for _, record := range records {
		info := record.info
		key := scanned{record.artifact, info.Scanner}
		if recorded, ok := last[key]; ok && !info.At.After(recorded) {
			counts.skip(legacymodel.TypeArtefactScanInfo, ReasonAlreadyRecorded)
			continue
		}
		last[key] = info.At
		counts.imported(legacymodel.TypeArtefactScanInfo)
		if r.o.DryRun {
			continue
		}
		if _, err := q.RecordScan(ctx, store.ScanRecord{
			ArtifactID: record.artifact, Scanner: info.Scanner, Kind: store.ScanKindUpload, Status: store.ScanSucceeded,
			StartedAt: info.At, FinishedAt: info.At, Details: info.Details,
		}); err != nil {
			return fmt.Errorf("legacy scan information %s: %w", info.id, err)
		}
	}
	return nil
}

// findingKey identifies a finding of the service.
type findingKey struct {
	artifact    int64
	datasource  string
	findingType scan.FindingType
	key         string
}

// writeEntries stores the findings of a batch, unassessed, and the rows that are kept
// as they are.
//
// A finding is stored for the artifact of its usage, with the times of its row: first
// and last seen, and the discovery date as the first discovery in the lineage of the
// usage unless an earlier one is recorded. Rows that are one finding to the service
// (usages that are one artifact, or keys odg-core told apart and the service does not)
// are stored once: with the data of the last row in the order of the primary key, as
// rows of different batches would be, seen from the earliest to the latest time any of
// them names and discovered at the earliest date.
func (r *run) writeEntries(ctx context.Context, q store.Queries, b *batch, counts *Counts) error {
	if r.o.DryRun {
		return nil
	}
	if len(b.findings) > 0 {
		resources := map[string]scan.Resource{}
		for i := range b.findings {
			resources[identity(b.findings[i].Resource)] = b.findings[i].Resource
		}
		refs, err := upsertResources(ctx, q, resources)
		if err != nil {
			return err
		}
		uploads := mergeFindings(b.findings, func(f *legacymodel.Finding) int64 {
			return *refs[identity(f.Resource)].ArtifactID
		})
		stored, _, err := q.UpsertFindings(ctx, uploads, store.UpsertFindingsOptions{DeferAssessment: true})
		if err != nil {
			return err
		}
		for _, ref := range stored {
			switch {
			case ref.Opened:
				counts.FindingsOpened++
			case ref.Changed || ref.Reopened:
				counts.FindingsChanged++
			}
		}
	}
	if len(b.metadata) == 0 {
		return nil
	}
	// One statement must not write a row twice: of entries with one key the last stays,
	// as it would if they came in different batches.
	position := map[string]int{}
	entries := make([]store.LegacyMetadata, 0, len(b.metadata))
	for i := range b.metadata {
		if at, ok := position[b.metadata[i].ID]; ok {
			entries[at] = b.metadata[i]
			continue
		}
		position[b.metadata[i].ID] = len(entries)
		entries = append(entries, b.metadata[i])
	}
	return q.PutLegacyMetadata(ctx, entries)
}

// mergeFindings returns the findings of a batch as uploads, one per finding of the
// service.
func mergeFindings(findings []legacymodel.Finding, artifactOf func(*legacymodel.Finding) int64) []store.FindingUpload {
	position := map[findingKey]int{}
	uploads := make([]store.FindingUpload, 0, len(findings))
	for i := range findings {
		f := &findings[i]
		upload := store.FindingUpload{
			ArtifactID: artifactOf(f), Datasource: f.Datasource, Type: f.Type, Data: f.Data,
			FirstSeenAt: f.FirstSeenAt, LastSeenAt: f.LastSeenAt, DiscoveredAt: f.DiscoveredAt,
		}
		key := findingKey{upload.ArtifactID, f.Datasource, f.Type, f.Key}
		at, ok := position[key]
		if !ok {
			position[key] = len(uploads)
			uploads = append(uploads, upload)
			continue
		}
		earlier := &uploads[at]
		upload.FirstSeenAt = earliest(earlier.FirstSeenAt, upload.FirstSeenAt)
		upload.DiscoveredAt = earliest(earlier.DiscoveredAt, upload.DiscoveredAt)
		if earlier.LastSeenAt.After(upload.LastSeenAt) {
			upload.LastSeenAt = earlier.LastSeenAt
		}
		uploads[at] = upload
	}
	return uploads
}

// earliest returns the earlier of two times, of which the zero time is none.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	default:
		return b
	}
}

// dryRun reads and maps every row and writes nothing. It counts what an import would
// count: what mapping decides is the same, and what an import decides against the
// database of the service (duplicates of rescorings, scan information that is recorded)
// is decided here by reading it.
func (r *run) dryRun(ctx context.Context) (*Report, error) {
	var err error
	if r.known, err = knownDecisions(ctx, r.o.Store); err != nil {
		return nil, err
	}
	r.cur = cursor{Phase: PhaseRows, Pass: passRescorings}
	started := time.Now()
	for r.cur.Phase == PhaseRows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pass := r.cur.Pass
		which, err := selectionOf(pass)
		if err != nil {
			return nil, err
		}
		entries, err := r.o.Source.entries(ctx, which, r.cur.LastID, r.o.BatchSize)
		if err != nil {
			return nil, err
		}
		b := r.mapEntries(entries)
		r.cur.Counts = merged(r.cur.Counts, &b.counts)
		switch pass {
		case passRescorings:
			var created []decisionKey
			if created, err = r.writeRescorings(ctx, r.o.Store.Queries, b, &r.cur.Counts); err == nil {
				for _, key := range created {
					r.known[key] = struct{}{}
				}
			}
		case passScanInfos:
			err = r.writeScanInfos(ctx, r.o.Store.Queries, b, &r.cur.Counts)
		}
		if err != nil {
			return nil, err
		}
		if b.rows > 0 {
			r.cur.LastID = b.lastID
		}
		if b.rows < r.o.BatchSize {
			r.cur.after()
		}
		r.processed += int64(b.rows)
		r.progress(PhaseRows, pass)
	}
	return &Report{
		Source: r.o.Source.Name(), DryRun: true, Counts: r.cur.Counts,
		Phases: []PhaseTiming{{Phase: PhaseRows, Items: r.processed, Duration: time.Since(started)}},
	}, nil
}
