-- Open Delivery Gear: initial schema.
--
-- Rules the schema enforces:
--   * Assessment data (artifacts, resources, findings, advisories, finding_lineage, rescorings, assessments,
--     events, scans, SBOMs) is never deleted by application code. "Gone" is a timestamp
--     (ended_at, resolved_at, revoked_at, deleted_at). Rows are deleted only from scan_tasks,
--     oidc_flows and refresh_tokens, and from evidence by its retention; retention drops whole monthly
--     partitions of scans and events.
--   * The scan unit is the artifact digest. Findings are facts about an artifact; triage
--     (rescorings, assessments) is about a usage (resources).
--   * A usage belongs to exactly one tenant: the same resource of the same component version
--     that policies of two tenants select is two rows of resources, each with its own
--     assessments. What belongs to the artifact (scans, SBOMs, findings, tasks) is shared.
--   * Every assessment stores the triage policy hash it was made under and its due date.
--
-- Every index names the statement it serves.

CREATE TABLE settings (                                  -- small coordination records
  key TEXT PRIMARY KEY,                                  -- 'active_triage_policy' -> {"hash": ...}; 'scanner/<name>' -> {"db_updated_at": ..., "cursor": ..., "cursor_checked_at": ..., "declared": {...}}; 'writeback/<scanner>' -> {"enabled": ...}
  value JSONB NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE triage_policies (                           -- versioned snapshots of the triage policy
  hash TEXT PRIMARY KEY,                                 -- triage.Policy.Hash
  config JSONB NOT NULL,                                 -- triage.Policy.JSON(): {findings: [...], external_assessments: [...]}, and writeback: [...] when the policy writes decisions back
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  activated_at TIMESTAMPTZ
);

CREATE TABLE artifacts (                                 -- content; the scan unit
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  digest TEXT NOT NULL UNIQUE,                           -- 'sha256:<hex>'; 'upload:<sha256 of the identity>' for digest-less legacy uploads and imports
  media_type TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revision BIGINT NOT NULL DEFAULT 0                     -- counts the times findings of the artifact were changed by something else than a scan report (an upload, an explicit resolve); with artifact_scans.last_changed_scan_id it says whether the findings are what a reader saw (PolicyResource.Revision)
);
CREATE TABLE artifact_sboms (                            -- one document per artifact, source and platform
  artifact_id BIGINT NOT NULL REFERENCES artifacts(id),
  source TEXT NOT NULL,                                  -- scanner name, or 'ocm' for SBOMs discovered with proven coverage of every platform
  platform TEXT NOT NULL DEFAULT '',                     -- "os/arch[/variant]"; '' when not platform-specific
  format TEXT NOT NULL,                                  -- 'cyclonedx' | 'spdx'
  content BYTEA NOT NULL,                                -- gzip-compressed document
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  components INTEGER,                                    -- the number of components of the document, for a CycloneDX document (its top-level components list); NULL when they are not counted: another format, a document that cannot be read. An inventory whose documents all have 0 is one of a scan that looked at nothing (see artifact_scans.last_content_version)
  PRIMARY KEY (artifact_id, source, platform)            -- SBOMParts, PutSBOM
);
CREATE TABLE artifact_scans (                            -- current scan state per artifact and scanner
  artifact_id BIGINT NOT NULL REFERENCES artifacts(id),
  scanner TEXT NOT NULL,
  last_scan_id BIGINT NOT NULL,
  last_status TEXT NOT NULL,
  last_finished_at TIMESTAMPTZ NOT NULL,
  last_db_updated_at TIMESTAMPTZ,
  last_platforms TEXT[] NOT NULL DEFAULT '{}',           -- platforms the last succeeded scan covered
  last_report_hash BYTEA,                                -- triage.ReportHash of the last succeeded scan; NULL when findings were changed since by something else than a full report (CommitScan then compares them all)
  last_succeeded_at TIMESTAMPTZ,                         -- when the last succeeded scan finished: an open finding of the scanner was seen then; NULL before the first
  last_changed_scan_id BIGINT,                           -- the last succeeded scan whose report differed from the one before it; equal to last_scan_id when the last scan changed something
  last_scanner_version TEXT NOT NULL DEFAULT '',         -- the version the scanner reported with the last scan, whatever it came to; '' when it gave none
  last_evidence_digest BYTEA,                            -- evidence.digest of the report the scan last_changed_scan_id committed: what a later scan with an unchanged report references; NULL when that report was committed without evidence, and before the first report
  last_content_version TEXT,                             -- the version the scanner declared when a content task of it for the artifact last ended with a report or as skipped ('' when it declared none); NULL before the first. A stored inventory without components is taken for what the artifact holds once the content was scanned by the version the scanner declares now, and is scanned once more before that
  PRIMARY KEY (artifact_id, scanner)                     -- ArtifactScans, EnqueueMatchForScanner (keyset on artifact_id), TrackedDigests
);
CREATE INDEX artifact_scans_succeeded_idx ON artifact_scans (scanner, last_succeeded_at);   -- StaleScans: the artifacts a scanner never scanned successfully or last did long ago
CREATE INDEX artifact_scans_evidence_idx ON artifact_scans (last_evidence_digest) WHERE last_evidence_digest IS NOT NULL;   -- SweepEvidence: evidence the scan state of an artifact names is kept
CREATE TABLE resources (                                 -- a usage: one resource of one component version, in one tenant
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant TEXT NOT NULL DEFAULT '',                       -- the tenant the usage belongs to: that of the policies selecting it; '' for imports, and for uploads that name none. Never changes.
  component_name TEXT NOT NULL,
  component_version TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'resource' CHECK (kind IN ('resource','source','runtime')),  -- non-resource kinds only from legacy uploads and imports
  name TEXT NOT NULL,
  type TEXT NOT NULL,
  version TEXT NOT NULL DEFAULT '',
  extra_identity JSONB NOT NULL DEFAULT '{}',
  extra_identity_key TEXT NOT NULL DEFAULT '',           -- scan.NormaliseExtraIdentity(omitVersion=false)
  lineage_key TEXT NOT NULL,                             -- scan.Resource.LineageKey (prefixed with the kind for non-resource kinds)
  labels JSONB NOT NULL DEFAULT '[]',                    -- resource labels of the descriptor (risk profile source)
  repository JSONB,                                      -- OCM repository spec it was resolved from; NULL for uploads and imports
  artifact_id BIGINT REFERENCES artifacts(id),           -- NULL until the digest is known, and while the usage may not be linked (link_error)
  link_error TEXT NOT NULL DEFAULT '',                   -- why the usage is not linked to the artifact its descriptor names (its tenant may not read the location); '' when nothing forbids the link
  origin TEXT NOT NULL CHECK (origin IN ('policy','upload','import')),
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  -- The tenant is part of the key and comes last: lookups by component (any tenant, or the visible ones) use the leading columns.
  UNIQUE (component_name, component_version, kind, name, type, version, extra_identity_key, tenant)  -- UpsertResource; ListResources and ResourcesOfComponentVersions by component
);
CREATE INDEX resources_artifact_idx ON resources (artifact_id, id);   -- usages of an artifact, in order: UsageFor, VisibleUsages, ArtifactTenants, MarkArtifactDirty, tracked-artifact checks, Reassess pairs, visibility of what belongs to an artifact
CREATE INDEX resources_lineage_idx ON resources (lineage_key);    -- ListResources by lineage (legacy artefact ids), discovery dates
CREATE INDEX resources_tenant_idx ON resources (tenant, id);      -- the usages of a tenant in the order of the list (ListResources by tenant or for a principal of few tenants); ListTenants (one probe per tenant)

CREATE SEQUENCE scan_policy_revision;
CREATE TABLE scan_policies (                             -- what to scan; API objects
  id TEXT PRIMARY KEY,                                   -- client-chosen, ^[a-z0-9]([a-z0-9._-]{0,251}[a-z0-9])?$
  tenant TEXT NOT NULL DEFAULT '',
  spec JSONB NOT NULL,
  origin JSONB NOT NULL DEFAULT '{}',                    -- {cluster, namespace, name} when mirrored from a custom resource
  generation BIGINT NOT NULL DEFAULT 1,
  expanded_generation BIGINT NOT NULL DEFAULT 0,         -- the generation of the spec the last finished expansion used (FinishExpansion); 0 before the first
  next_expand_at TIMESTAMPTZ NOT NULL DEFAULT now(),     -- an expansion in progress holds it in the future as its lease
  last_expanded_at TIMESTAMPTZ,
  last_error TEXT,
  expansion_failures INT NOT NULL DEFAULT 0,             -- failed expansions in a row; the scheduler derives its backoff from it
  summary JSONB NOT NULL DEFAULT '{}',
  summary_revision BIGINT NOT NULL DEFAULT 0,
  summary_generation BIGINT NOT NULL DEFAULT 0,          -- the expanded_generation the stored summary was computed for (read when the summariser claimed it); 0 before the first summary
  summary_resources BYTEA,                               -- ResourcesDigest of the usages the policy selected when the summary was saved: another one gives a new summary_revision although the summary says the same (SaveSummary); NULL before the first summary
  traceparent TEXT,                                      -- W3C traceparent of the last PUT; cleared by the expansion that picks it up
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at TIMESTAMPTZ
);
CREATE INDEX scan_policies_due_idx ON scan_policies (next_expand_at) WHERE deleted_at IS NULL;                   -- ClaimDuePolicy, ExpansionLag
CREATE INDEX scan_policies_revision_idx ON scan_policies (summary_revision);                                    -- ListPolicies (order and since_revision)
CREATE INDEX scan_policies_origin_idx ON scan_policies ((origin->>'cluster'), (origin->>'namespace')) WHERE deleted_at IS NULL;  -- ListPolicies and ListPolicyResources by origin
CREATE INDEX scan_policies_tenant_idx ON scan_policies (tenant, id) WHERE deleted_at IS NULL;                   -- ListPolicyResources and ListPolicies by tenant
CREATE TABLE policy_resources (                          -- which policy selects which usage (always one of its own tenant); ended, never deleted
  policy_id TEXT NOT NULL REFERENCES scan_policies(id),
  resource_id BIGINT NOT NULL REFERENCES resources(id),
  started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  ended_at TIMESTAMPTZ,
  PRIMARY KEY (policy_id, resource_id, started_at)       -- the history of what a policy selected
);
CREATE UNIQUE INDEX policy_resources_active_idx ON policy_resources (policy_id, resource_id) WHERE ended_at IS NULL;  -- SetPolicyResources, ListResources by policy, ListPolicyResources
CREATE INDEX policy_resources_resource_idx ON policy_resources (resource_id) WHERE ended_at IS NULL;                 -- MarkDirty, tracked-artifact checks, policies of a resource

-- The marks are rows of their own and not columns of scan_policies: every transaction that changes
-- what a summary shows writes one as its last statement, and must neither wait for nor block the
-- writers of the policy itself (a put, an expansion setting the selection).
CREATE SEQUENCE summary_mark_seq;                        -- numbers the marks and the claims of policy summaries: what has the higher number came later
CREATE TABLE summary_marks (                             -- which policy summaries are out of date and who computes them; one row per policy, kept
  policy_id TEXT PRIMARY KEY REFERENCES scan_policies(id),  -- MarkDirty (and every method that marks), SaveSummary
  dirty_seq BIGINT,                                      -- number of the last mark; NULL while the summary is current
  dirty_at TIMESTAMPTZ,                                  -- since when the summary is out of date; NULL while it is current
  claim_seq BIGINT,                                      -- number of the last claim by a summariser (ClaimDirty); a mark with a higher number was set after it
  claimed_at TIMESTAMPTZ,                                -- when that claim was made
  claimed_until TIMESTAMPTZ,                             -- lease of that claim; NULL once the summary was saved
  claim_generation BIGINT,                               -- expanded_generation of the policy when that claim was made: what SaveSummary stores as summary_generation
  CHECK ((dirty_seq IS NULL) = (dirty_at IS NULL))
);
CREATE INDEX summary_marks_dirty_idx ON summary_marks (dirty_at) WHERE dirty_at IS NOT NULL;   -- ClaimDirty (dirty longest first), SummaryDirtyAge

CREATE TABLE scans (                                     -- history of executed scans; monthly partitions
  id BIGINT GENERATED ALWAYS AS IDENTITY,
  artifact_id BIGINT NOT NULL,                           -- no FK: partitioned table
  scanner TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('content','match','push','upload')),
  status TEXT NOT NULL CHECK (status IN ('succeeded','failed','skipped')),
  target TEXT,
  scanner_version TEXT,
  db_updated_at TIMESTAMPTZ,
  platforms TEXT[] NOT NULL DEFAULT '{}',                -- platforms the scan covered
  cause TEXT NOT NULL DEFAULT '',                        -- cause of the task that ran it
  started_at TIMESTAMPTZ NOT NULL,
  finished_at TIMESTAMPTZ NOT NULL,
  details JSONB NOT NULL DEFAULT '{}',
  error TEXT,
  evidence_digest BYTEA,                                 -- evidence.digest (kind 'report'): what the scanner delivered; NULL for a scan without report (failed, skipped, uploaded) and for a report that was committed without evidence. No foreign key: see evidence
  evidence_scan_id BIGINT,                               -- the scan the evidence was delivered for: the scan itself when its report said something else than the one before it, otherwise the last scan before it whose report did (the times in the evidence are those of that scan); NULL without evidence
  PRIMARY KEY (id, finished_at)
) PARTITION BY RANGE (finished_at);
CREATE TABLE scans_default PARTITION OF scans DEFAULT;
CREATE INDEX scans_artifact_idx ON scans (artifact_id, scanner, finished_at DESC);   -- ListScans by digest and scanner, newest first
CREATE INDEX scans_evidence_idx ON scans (evidence_digest) WHERE evidence_digest IS NOT NULL;   -- SweepEvidence: evidence a retained scan references is kept

-- What scanners delivered, kept as it was received: the evidence the findings are derived from. A document is
-- addressed by its content, the SHA-256 of its bytes, and stored once however many scans deliver it. A row is
-- written once and never changed.
--
-- The evidence of a scan is its report in the form of the scanner contract (store.ReportEvidence says how the
-- bytes come about). The SBOM documents a report carries are documents of their own (kind 'sbom'), which the
-- report names in the order they stand in it: an SBOM is as large as the rest of a report or larger, and as
-- a document of its own it is stored once for every report that carries it. The digest of a report is that of
-- the whole report, with its SBOM documents in place, so whoever reads the evidence of a scan gets one
-- document and can check it against the digest; what is stored as its content has the digests where the SBOM
-- documents stand.
--
-- Evidence is referenced by the scans it was delivered for and by the scans after them whose report said the
-- same (scans.evidence_digest), and by the scan state of the artifact (artifact_scans.last_evidence_digest).
-- Neither is a foreign key: a scan whose report changed nothing writes no row here and reads none, and takes
-- no lock on a row that the scans of a re-match wave share. Evidence that neither references any more is
-- removed when a retention is configured (store.SweepEvidence): this is the one table besides the work queue
-- and the login state that rows are deleted from.
CREATE TABLE evidence (
  digest BYTEA NOT NULL,                                 -- SHA-256 of the document; of a report: with its SBOM documents in place
  kind TEXT NOT NULL CHECK (kind IN ('report','sbom')),  -- part of the key: nothing can stand for a document of the other kind by having its digest
  media_type TEXT NOT NULL,                              -- 'application/vnd.ocm.software.odg.scan-report.v1+json'; of an SBOM the media type of its format
  size BIGINT NOT NULL,                                  -- bytes of the document, uncompressed; of a report: with its SBOM documents in place
  content BYTEA NOT NULL,                                -- gzip-compressed: an SBOM document as it is; a report with each SBOM document replaced by the JSON string "sha256:<hex of its digest>"
  parts BYTEA[] NOT NULL DEFAULT '{}',                   -- of a report: the digests of its SBOM documents (kind 'sbom'), in the order they stand in it
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),         -- when the document was first delivered: what the retention counts from
  PRIMARY KEY (digest, kind),                            -- CommitScan (insert-or-nothing), ScanEvidence, WriteEvidence, the walk of SweepEvidence
  CHECK (kind = 'report' OR parts = '{}')
);
ALTER TABLE evidence ALTER COLUMN content SET STORAGE EXTERNAL;   -- compressed already: the database must not try again
CREATE INDEX evidence_parts_idx ON evidence USING GIN (parts) WHERE parts <> '{}';   -- SweepEvidence: an SBOM document a stored report names is kept

CREATE TABLE scan_tasks (                                -- the work queue; a finished task is deleted
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('resolve','content','match','writeback')),
  scanner TEXT NOT NULL DEFAULT '',                      -- '' for resolve
  artifact_id BIGINT REFERENCES artifacts(id),           -- content, match, writeback
  resource_id BIGINT REFERENCES resources(id),           -- resolve
  mode TEXT NOT NULL DEFAULT 'binary' CHECK (mode IN ('binary','sbom','sbom_with_binary_fallback')),
  priority SMALLINT NOT NULL CHECK (priority IN (1,2,4,8)),
  state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','waiting','failed')),
  enqueued_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  not_before TIMESTAMPTZ NOT NULL DEFAULT now(),
  attempts INT NOT NULL DEFAULT 0,
  lease_owner TEXT,
  lease_expires_at TIMESTAMPTZ,
  external_id TEXT,                                      -- id returned by an asynchronous scanner
  details JSONB,                                         -- what the requester of the scan under external_id decided then and says about the scan when its report is committed; NULL without external_id
  traceparent TEXT,                                      -- W3C traceparent of what caused the task
  trace_link BOOLEAN NOT NULL DEFAULT false,             -- true for fan-out causes (re-match wave): the task span links to it instead of becoming its child
  cause TEXT NOT NULL DEFAULT '',                        -- expansion | resolve | rematch | resync | change_feed | trigger | retry | writeback
  rerun BOOLEAN NOT NULL DEFAULT false,                  -- asked for again while it was running: FinishTask makes it pending once more (a scan as a match task) instead of deleting it. A match task that became a content task while it was worked on runs once more as that, whatever this says
  last_error TEXT,
  CHECK ((kind = 'resolve') = (resource_id IS NOT NULL)),
  CHECK ((kind = 'resolve') = (artifact_id IS NULL))
);
-- A scanner has two lanes: its scans (content and match, one task per artifact) and the write-backs of triage
-- decisions to its source (one task per artifact). A write-back never stands in the way of a scan, nor a scan in
-- the way of a write-back: each lane has its own unique index and its own index to claim by.
CREATE UNIQUE INDEX scan_tasks_artifact_idx ON scan_tasks (scanner, artifact_id) WHERE artifact_id IS NOT NULL AND kind <> 'writeback';  -- Enqueue (one scan task per scanner and artifact), WaveRemaining
CREATE UNIQUE INDEX scan_tasks_writeback_idx ON scan_tasks (scanner, artifact_id) WHERE kind = 'writeback';                             -- one write-back task per scanner and artifact
CREATE UNIQUE INDEX scan_tasks_resolve_idx ON scan_tasks (resource_id) WHERE kind = 'resolve';                                          -- Enqueue (one resolve task per resource), tasks of a resource
CREATE INDEX scan_tasks_claim_priority_idx ON scan_tasks (scanner, priority DESC, enqueued_at) WHERE state IN ('pending','waiting') AND kind <> 'writeback';    -- Claim
CREATE INDEX scan_tasks_claim_age_idx ON scan_tasks (scanner, enqueued_at) WHERE state IN ('pending','waiting') AND kind <> 'writeback';                        -- Claim (oldest first)
CREATE INDEX scan_tasks_claim_writeback_idx ON scan_tasks (scanner, enqueued_at) WHERE kind = 'writeback' AND state = 'pending';                                -- ClaimWriteback
CREATE INDEX scan_tasks_by_artifact_idx ON scan_tasks (artifact_id);                                                                    -- tasks of an artifact: ListTasks by digest, ListPolicyResources

-- What a source knows about a vulnerability itself, whatever artifact and package it was found in: the
-- members of the data of a vulnerability finding that describe the advisory (cve, aliases, summary,
-- recommendation, urls, cvss_score, cvss_v3_score, cvss, severity, rating_source; those the finding has).
-- A row is addressed by its content: the same advisory reported for a thousand artifacts is one row, and a
-- source that reports another text or another score creates a new row. A row is written once and never
-- changed or deleted, also when no finding references it any more: a finding moves to the row its own last
-- report names when that report is committed, and no commit touches the findings of other artifacts.
--
-- The address of the content is the SHA-256 of the data as PostgreSQL writes a JSONB value as text: whatever the
-- order of the members and the white space it was sent with, the same content has the same address. The function
-- is the one definition of it, for the column and for the statements that look a row up. It is declared immutable
-- although the conversion to UTF-8 it uses is only stable: in a database the conversion from its encoding never changes.
CREATE FUNCTION advisory_content_hash(data JSONB) RETURNS BYTEA
  LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
  AS $$ SELECT sha256(convert_to(data::text, 'UTF8')) $$;
CREATE TABLE advisories (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,    -- the data of findings by their reference (reads of findings, Reassess)
  datasource TEXT NOT NULL,                              -- the scanner, or the uploader, that reported it: findings.datasource
  advisory_id TEXT NOT NULL,                             -- the id the source reports the vulnerability under: the member cve
  data JSONB NOT NULL,                                   -- the advisory members, in the shape they have in the data of a finding
  content_hash BYTEA NOT NULL GENERATED ALWAYS AS (advisory_content_hash(data)) STORED,   -- the address of the content
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (datasource, advisory_id, content_hash)         -- CommitScan and UpsertFindings: the row of an advisory that is reported, and insert-or-nothing for one that is new
);
CREATE TABLE findings (                                  -- facts a scanner reported about an artifact; append-only
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  artifact_id BIGINT NOT NULL REFERENCES artifacts(id),
  type TEXT NOT NULL,
  datasource TEXT NOT NULL,
  key TEXT NOT NULL,                                     -- triage.ObservationKey
  subject_keys TEXT[] NOT NULL,                          -- triage.FindingSubject
  subject_ids TEXT[] NOT NULL,
  lineage_subject TEXT NOT NULL,                         -- triage.LineageSubject
  data JSONB NOT NULL,                                   -- payload in the legacy per-type `data` shape, including `severity` where the type has one (triage categorises from it); of a finding with an advisory only the members that describe the occurrence (package_name, package_version, purl and whatever else the source says about it)
  advisory_ref BIGINT,                                   -- advisories.id: the advisory the last report of the finding named, whose data together with `data` is the payload; NULL for types without advisories. No foreign key: the rows are never deleted, and the check would lock the row of an advisory, which the findings of many artifacts share, with every finding written
  platforms TEXT[] NOT NULL DEFAULT '{}',                -- platforms reporting the finding; '{}' when the scanner attributes none
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  first_scan_id BIGINT,
  last_scan_id BIGINT,
  resolved_at TIMESTAMPTZ,                               -- set when a later scan no longer reports it, or on an explicit delete
  resolved_by_scan_id BIGINT,
  CHECK ((type = 'finding/vulnerability') = (advisory_ref IS NOT NULL)),   -- a vulnerability has an advisory, a finding of another type has none (store.SplitFinding)
  UNIQUE (artifact_id, type, datasource, key)            -- CommitScan and UpsertFindings (one finding per artifact, type, datasource and key); the findings of an artifact: pairs of a usage (Reassess)
);
CREATE INDEX findings_subject_ids_idx ON findings USING GIN (subject_ids);       -- findings a rescoring can match (Reassess by rescoring)
-- The key columns are compared byte by byte (COLLATE "C"): every assessment looks its discovery up
-- here, and a comparison under a linguistic collation costs three to four times as much.
CREATE TABLE finding_lineage (                           -- first discovery per usage lineage; never collected
  lineage_key TEXT COLLATE "C" NOT NULL,                 -- resources.lineage_key
  type TEXT COLLATE "C" NOT NULL,
  subject TEXT COLLATE "C" NOT NULL,                     -- findings.lineage_subject
  first_discovered_at DATE NOT NULL,
  PRIMARY KEY (lineage_key, type, subject)               -- discovery date of a (usage lineage, finding): Reassess
);

CREATE TABLE users (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  issuer TEXT NOT NULL,
  subject TEXT NOT NULL,
  email TEXT,
  display_name TEXT,
  roles JSONB NOT NULL DEFAULT '[]',                     -- [{role, tenants: [regex]}]
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_login_at TIMESTAMPTZ,
  UNIQUE (issuer, subject)                               -- UpsertUser
);
CREATE TABLE refresh_tokens (
  token_hash BYTEA PRIMARY KEY,                          -- RotateRefreshToken, RevokeRefreshToken, DeleteRefreshToken
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at TIMESTAMPTZ NOT NULL,
  login_at TIMESTAMPTZ NOT NULL                          -- the login the chain of tokens started with; a rotation copies it to the successor (the age of the session)
);
CREATE INDEX refresh_tokens_user_idx ON refresh_tokens (user_id);   -- DeleteRefreshTokensOfUser, and the cascade when a user is removed
CREATE TABLE oidc_flows (
  state TEXT PRIMARY KEY,                                -- TakeOIDCFlow
  provider TEXT NOT NULL,
  nonce TEXT NOT NULL,
  verifier TEXT NOT NULL,
  redirect TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE rescorings (                                -- triage decisions; revoked, never deleted
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant TEXT NOT NULL DEFAULT '',                       -- the usages it applies to are those of this tenant; '' applies to the usages of every tenant
  finding_type TEXT NOT NULL,
  subject_key TEXT NOT NULL,                             -- Subject.Keys[0]
  subject_ids TEXT[] NOT NULL,
  subject JSONB NOT NULL,                                -- reduced selector as submitted
  evidence JSONB NOT NULL DEFAULT '{}',                  -- snapshot of the finding data the decision was made on
  scope TEXT NOT NULL CHECK (scope IN ('global','component','artefact','single')),
  component_name TEXT,
  resource_name TEXT,
  extra_identity_key TEXT,                               -- version-less; empty = any extra identity; what matching uses
  extra_identity JSONB,                                  -- the version-less extra identity as submitted, of which extra_identity_key is the normalised form; NULL = none
  resource_version TEXT,
  component_version TEXT,                                -- scope 'single' only (legacy rule); NULL otherwise
  artefact_kind TEXT,                                    -- scopes 'artefact' and 'single'; NULL = any kind
  severity TEXT NOT NULL,
  comment TEXT,
  justification TEXT CHECK (justification IN ('component_not_present','vulnerable_code_not_present','vulnerable_code_not_in_execute_path','vulnerable_code_cannot_be_controlled_by_adversary','inline_mitigations_already_exist')),  -- triage.Justification: why the finding does not affect the usage, in the words of VEX; NULL when none is given. Only with a severity of value 0, which the service checks against the policy
  origin TEXT NOT NULL DEFAULT 'manual' CHECK (origin IN ('manual','vex')),  -- how the decision came in: made as a rescoring (API, legacy routes, legacy import), or read from a VEX document
  allowed_processing_time_seconds BIGINT,
  due_date DATE,
  matching_rules TEXT[] NOT NULL DEFAULT '{}',
  triage_policy TEXT NOT NULL,                           -- hash in force when decided
  author_id UUID REFERENCES users(id) ON DELETE SET NULL,
  author JSONB NOT NULL DEFAULT '{}',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  revoked_at TIMESTAMPTZ,
  revoked_by UUID REFERENCES users(id) ON DELETE SET NULL,
  CHECK ((scope = 'global') = (component_name IS NULL)),
  CHECK ((scope IN ('artefact','single')) = (resource_name IS NOT NULL)),
  CHECK ((scope = 'single') = (resource_version IS NOT NULL))
);
CREATE INDEX rescorings_subject_ids_idx ON rescorings USING GIN (subject_ids) WHERE revoked_at IS NULL;   -- candidate rescorings of few findings (Reassess of a small scope, ApplicableRescorings)
CREATE INDEX rescorings_tenant_idx ON rescorings (tenant) WHERE tenant <> '';                             -- ListTenants: the tenants rescorings are bound to (most apply to every tenant and name none)
CREATE TABLE assessments (                               -- materialised effective state per usage and finding
  resource_id BIGINT NOT NULL REFERENCES resources(id),
  finding_id BIGINT NOT NULL REFERENCES findings(id),
  type TEXT NOT NULL,                                    -- findings.type
  datasource TEXT NOT NULL,                              -- findings.datasource: summaries are per datasource and need no join
  state TEXT NOT NULL CHECK (state IN ('open','resolved')),   -- resolved: the finding is resolved; open includes effective value 0
  severity TEXT NOT NULL,                                -- categorisation of the scanner result under triage_policy
  severity_value INT NOT NULL,
  effective_severity TEXT NOT NULL,
  effective_value INT NOT NULL,
  rescoring_id UUID,
  discovered_at DATE NOT NULL,
  due_date DATE,                                         -- fixed when assessed; NULL when effective_value = 0 or no deadline
  triage_policy TEXT NOT NULL,                           -- hash of the policy the row was assessed under: the one in force for open rows; a resolved row keeps the hash it had when it was last open
  external_applied BOOLEAN NOT NULL DEFAULT false,       -- the effective state comes from an accepted external assessment
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (resource_id, finding_id)                  -- Reassess batches, assessments of a usage
);
-- ListAssessments: the order "due date (none last), effective value descending, resource, finding" as one
-- ascending key, so that the position after a page is one row comparison and every page costs the same.
CREATE INDEX assessments_page_idx ON assessments ((COALESCE(due_date, 'infinity'::date)), (-effective_value), resource_id, finding_id) WHERE state = 'open';
CREATE INDEX assessments_finding_idx ON assessments (finding_id, resource_id);                                                    -- assessments of a finding, in order (ReassessAll)
-- What the open assessments of a usage add up to. Lists of resources, resource reports and policy summaries
-- read these rows and aggregate nothing. Whatever writes assessments rewrites the rows of the usages concerned
-- from the assessments, in the same transaction and after it locked them, so a row always says what the
-- committed assessments say. A row whose last open assessment ended is kept with zero counts.
CREATE TABLE resource_summaries (                        -- open assessments per usage, finding type and datasource
  resource_id BIGINT NOT NULL REFERENCES resources(id),
  type TEXT NOT NULL,                                    -- assessments.type
  datasource TEXT NOT NULL,                              -- assessments.datasource
  findings INT NOT NULL DEFAULT 0,                       -- open assessments, effective value 0 included; 0 = nothing is open, and readers leave the row out
  open INT NOT NULL DEFAULT 0,                           -- of them those something is to be done about: effective value above 0
  worst_severity TEXT NOT NULL DEFAULT '',               -- effective categorisation with the highest value among them; of several with that value the id that sorts first
  worst_value INT NOT NULL DEFAULT 0,
  earliest_due DATE,                                     -- earliest due date among them; NULL when none has one
  revision BIGINT NOT NULL DEFAULT 0,                    -- counts the assessment runs that wrote an assessment of the group, whatever became of the counts: a reader that saw another number has seen other assessments (PolicyResource.Revision)
  PRIMARY KEY (resource_id, type, datasource)            -- SummaryRows (ListResources, ListPolicyResources, GetPolicyResource), PolicySummary; the rows an assessment run locks and rewrites
);

CREATE TABLE events (                                    -- append-only history and audit; monthly partitions
  id BIGINT GENERATED ALWAYS AS IDENTITY,
  at TIMESTAMPTZ NOT NULL DEFAULT now(),
  kind TEXT NOT NULL,
  actor TEXT NOT NULL DEFAULT '',                        -- user id, 'scanner/<name>', 'system'
  tenant TEXT NOT NULL DEFAULT '',                       -- of an event that names a resource: the tenant of that usage (AppendEvents and the assessment sees to it); otherwise the tenant of the policy or rescoring it is about, '' for the service as a whole
  artifact_id BIGINT, resource_id BIGINT, finding_id BIGINT, rescoring_id UUID, policy_id TEXT, scan_id BIGINT,
  data JSONB NOT NULL DEFAULT '{}',
  PRIMARY KEY (id, at)
) PARTITION BY RANGE (at);
CREATE TABLE events_default PARTITION OF events DEFAULT;
CREATE INDEX events_assessment_idx ON events (resource_id, finding_id, at DESC) WHERE kind = 'assessment.changed';   -- ListAssessmentsAsOf (state of a pair at an instant)
CREATE INDEX events_external_idx ON events (finding_id, at DESC) WHERE kind = 'external_assessment.changed';       -- ListAssessmentsAsOf (what a source said about a finding at an instant)
CREATE INDEX events_kind_idx ON events (kind, at DESC);                                                              -- ListEvents by kind, newest first
CREATE INDEX events_time_idx ON events (at DESC, id DESC);                                                           -- ListEvents without a kind (everything, a tenant's, a policy's), newest first: the order is read off the index
CREATE INDEX events_resource_idx ON events (resource_id, at DESC) WHERE resource_id IS NOT NULL;                     -- ListEvents by resource: what happened to a usage (its assessments, and whatever else names it)
CREATE INDEX events_artifact_idx ON events (artifact_id, at DESC) WHERE resource_id IS NULL AND artifact_id IS NOT NULL;  -- ListEvents by resource: what happened to the artifact a usage is (findings, what their source says)

CREATE TABLE rate_limits (                               -- shared token buckets (registry hosts)
  key TEXT PRIMARY KEY,                                  -- TakeToken
  tokens DOUBLE PRECISION NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE legacy_metadata (                           -- legacy non-finding datatypes, stored verbatim
  id CHAR(64) PRIMARY KEY,
  type TEXT NOT NULL,
  datasource TEXT NOT NULL,
  component_name TEXT, component_version TEXT, artefact_kind TEXT,
  artefact_name TEXT, artefact_version TEXT, artefact_type TEXT,
  extra_identity_key TEXT NOT NULL DEFAULT '',
  referenced_type TEXT,
  artefact JSONB NOT NULL, meta JSONB NOT NULL, data JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at TIMESTAMPTZ
);
CREATE INDEX legacy_metadata_lookup_idx ON legacy_metadata (type, component_name, artefact_name);   -- ListLegacyMetadata

CREATE TABLE operations (                                -- long-running work with progress and resume; rows are kept as history
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('triage_policy_activation','legacy_import','rematch_wave')),
  subject TEXT NOT NULL,                                 -- policy hash | legacy source fingerprint | scanner name
  state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','succeeded','failed','superseded')),
  cursor JSONB NOT NULL DEFAULT '{}',                    -- resume position, written in the same transaction as the batch it describes
  processed BIGINT NOT NULL DEFAULT 0,
  total BIGINT,                                          -- NULL when unknown
  actor TEXT NOT NULL DEFAULT 'system',
  traceparent TEXT,
  lease_owner TEXT,
  lease_expires_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  started_at TIMESTAMPTZ,
  finished_at TIMESTAMPTZ,
  error TEXT
);
CREATE UNIQUE INDEX operations_active_idx ON operations (kind, subject) WHERE state IN ('pending','running');                                             -- CreateOperation: one active operation per kind and subject; ClaimOperation
CREATE UNIQUE INDEX operations_one_activation_idx ON operations (kind) WHERE kind = 'triage_policy_activation' AND state IN ('pending','running');        -- CreateOperation: one activation at a time

CREATE TABLE external_assessments (                      -- what a source ODG does not control says about a finding; current state, history in events
  finding_id BIGINT NOT NULL REFERENCES findings(id),
  source TEXT NOT NULL,                                  -- datasource of the finding, e.g. 'blackduck'
  status TEXT NOT NULL,                                  -- the source's own status literal
  comment TEXT NOT NULL DEFAULT '',
  automated BOOLEAN NOT NULL DEFAULT false,              -- set by the source's automation, not by a person
  source_updated_at TIMESTAMPTZ,                         -- when the source says the state was set; NULL when it gives none
  observed_at TIMESTAMPTZ NOT NULL DEFAULT now(),        -- when ODG first saw this state
  raw JSONB NOT NULL DEFAULT '{}',                       -- the source's payload, kept so it can be normalised again
  PRIMARY KEY (finding_id, source)                       -- external assessments of a batch of findings (Reassess)
);

-- What the source of a finding is to hold as its triage state, and what was last written there. A row belongs
-- to one finding of a source the triage policy in force writes decisions back to (triage.WritebackSource); a
-- finding of any other source has none. The desired state is one per finding, whoever uses the artifact: it is
-- a decision only when every usage of the artifact, of every tenant, has the finding rescored to the same
-- status of the source (triage.Policy.WritebackFor). Whatever assesses a finding locks its row and works the
-- state out again from the assessments of all usages, in the same transaction and after its last assessment
-- is written, so a row always says what the committed assessments say. Rows are kept.
CREATE TABLE source_writebacks (
  finding_id BIGINT PRIMARY KEY REFERENCES findings(id),  -- the rows an assessment run locks and rewrites; Writebacks (what the API shows of a finding)
  source TEXT NOT NULL,                                  -- findings.datasource: the scanner the state is written through
  artifact_id BIGINT NOT NULL REFERENCES artifacts(id),  -- findings.artifact_id: what is pending is written artifact by artifact
  desired_status TEXT NOT NULL,                          -- the status the source is to hold: the one the policy maps the decision of every usage to, or its literal for a finding nobody decided about
  desired_comment TEXT NOT NULL DEFAULT '',              -- the comment to go with it; '' for a finding nobody decided about
  desired_at TIMESTAMPTZ NOT NULL DEFAULT now(),         -- when the desired state last changed
  pending BOOLEAN NOT NULL DEFAULT false,                -- the desired state is still to be written. Set when it changes to something else than what was written last; a finding nothing was ever written for is not set back. Cleared when it is written, or found to be gone at the source (not_found)
  written_status TEXT,                                   -- the status that was written last; NULL before the first write
  written_comment TEXT NOT NULL DEFAULT '',
  written_at TIMESTAMPTZ,                                -- when it was written; NULL before the first write
  result TEXT CHECK (result IN ('written','unchanged','not_found','failed')),  -- how the last attempt to write the desired state ended; NULL before the first
  attempts INT NOT NULL DEFAULT 0,                       -- attempts to write the desired state that failed
  last_error TEXT NOT NULL DEFAULT ''                    -- what the source said when the last attempt failed or found nothing
);
CREATE INDEX source_writebacks_pending_idx ON source_writebacks (source, artifact_id) WHERE pending;   -- PendingWritebacks, PendingWritebackCounts, the tasks for what is pending when write-back is enabled for a scanner or a policy is put in force
