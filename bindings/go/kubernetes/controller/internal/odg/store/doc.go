// Package store is the PostgreSQL persistence of the Open Delivery Gear service: the
// inventory (artifacts, the resources using them, the policies selecting them), the work
// queue, findings and their assessments, events, operations and the small records the
// processes of the service coordinate through.
//
// # Transactions
//
// Every data method is defined once, on [Queries]. Two types carry that method set:
//
//   - [Store] runs each method on the connection pool. A method is then atomic on its own:
//     one that needs several statements runs them in a transaction it begins and commits.
//   - [Tx], handed to the function of [Store.InTx], runs each method inside that one
//     transaction. Nothing a method does there is committed before the function returns
//     nil, and a method never begins or ends a transaction of its own.
//
// So a caller that needs several methods to succeed or fail together calls them on the Tx
// of one InTx, and a caller that needs one method calls it on the Store. There is no
// third way: no method takes a transaction as an argument, and none commits behind the
// back of a caller that holds a Tx.
//
// A method that fails on a Tx may have left the transaction unusable; return the error
// from the InTx function so that everything is rolled back. The sentinel errors of this
// package ([ErrNotFound], [ErrOperationActive], [ErrTenantConflict], [ErrClusterConflict],
// [ErrOtherTenant], [ErrLeaseLost], [ErrNotFailed], [ErrInvalidPageToken],
// [ErrFindingNotKeyed]) and the
// [ReportError] of a report that is refused for its content are the exception: they are
// detected without a failing statement, and the transaction stays usable after them.
// Where a method could have written before it finds one of them out
// ([Queries.CommitScan], [Queries.SaveSummary]), it takes back what it wrote.
//
// Transactions run at PostgreSQL's default isolation level, READ COMMITTED. Methods whose
// name starts with Claim select rows FOR UPDATE SKIP LOCKED and change them so that they
// stay claimed after the statement, for a lease: [Queries.Claim],
// [Queries.ClaimDuePolicy], [Queries.ClaimOperation] and [Queries.ClaimDirty]. None of
// them keeps a lock, so what is claimed is worked on outside any transaction.
//
// Whether work is due and whether a lease has expired is always decided against the clock
// of the database (now() in the statement that claims, reaps or extends), never against
// the clock of a process, so a database clock that steps back delays work by at most the
// step and never loses it.
//
// A few methods exist on [Store] alone, because they work with session state or change
// the schema, or run as several transactions, or must be the transaction that takes a
// lock first, and cannot take part in a caller's transaction: [Store.Migrate],
// [Store.EnsurePartitions], [Store.EnsurePartitionsRange],
// [Store.DropExpiredPartitions], [Store.SweepEvidence], [Store.RunActivation],
// [Store.EnsureTriagePolicy], [Store.RecordScannerDeclaration] and
// [Store.SetScannerWriteback].
//
// # Locks
//
// A transaction holds the locks it takes until it ends. Two transactions that take the
// same locks in different order can end up waiting for each other, and PostgreSQL then
// ends one of them with an error. So that this does not happen, everything that writes
// takes its locks in one order. The order binds every method of the store and every
// caller that combines methods in one transaction:
//
//  1. The scan policy the transaction is about: the row of the policy and its references
//     to resources ([Queries.PutPolicy], [Queries.DeletePolicy],
//     [Queries.SetPolicyResources], [Queries.FinishExpansion], [Queries.SaveSummary]).
//     A transaction is about one policy at most.
//  2. Resources ([Queries.UpsertResource], [Queries.UpsertRefusedResource],
//     [Queries.LinkArtifact], which create the artifacts they link to), in a stable
//     order of the caller, for example sorted by identity.
//  3. Artifacts: the rows of the artifacts whose scan state, SBOMs, findings or
//     assessments the transaction writes, in the order of their ids
//     ([Queries.CommitScan], [Queries.RecordScan], [Queries.PutSBOM],
//     [Queries.UpsertFindings], [Queries.ResolveFinding], [Queries.Reassess],
//     [Queries.ReassessAll]). What belongs to an artifact, that is its scan state and
//     SBOMs, the findings reported for it and what their source says about them, is
//     only written by a transaction that holds the lock of the artifact. Those rows
//     therefore need no order among themselves. A transaction that takes a usage away
//     from an artifact, by linking it to another one or to none
//     ([Queries.UpsertRefusedResource]), locks that artifact as well, here and not
//     when it writes the resource: the Reassess that brings the assessments of the
//     usage to an end takes it together with the artifacts the usages are linked to,
//     in the one order. Until then a report committed for the artifact may still
//     assess the usage; after it none does.
//  4. Evidence: the documents the report a transaction commits is kept as, that is
//     the report and the SBOM documents it carries ([Queries.CommitScan] with
//     evidence), taken by one statement in the order of their digests. A document is a
//     row the scans of every artifact share: it is addressed by its content, written
//     once and never changed. The statement takes each document as it finds it: one
//     that is not stored is inserted; one that is stored is locked against being
//     removed, and left as it is; one that another transaction is inserting, or that
//     the retention is removing, is waited for and then locked or inserted. Whoever is
//     waited for is past this place, and takes only locks that follow it from then on;
//     whoever waits holds only locks that precede it, and its own documents, which
//     sort before the one it waits for. Two commits that bring the same document
//     therefore run one after the other where they meet and never wait for each
//     other. The retention ([Store.SweepEvidence]) waits for no document: it locks
//     what it may remove and leaves out what is locked, in a transaction that takes no
//     other lock of this list. A commit whose report says what the report before it
//     said takes no document: it references the one the scan state of its artifact
//     names, which is kept for as long as the state names it.
//  5. Advisories: the rows of the advisories that findings the transaction stores
//     reference and that are not stored yet ([Queries.CommitScan],
//     [Queries.UpsertFindings]), inserted by one statement in the order of datasource,
//     id and content hash. An advisory is a row many artifacts share, so it is written
//     in a way that locks nothing that exists: a row is addressed by its content,
//     written once and never changed, an advisory that is stored is found by reading,
//     and one that is not is inserted as "insert or nothing". The one wait is that of
//     a transaction which brings an advisory another transaction inserted and has not
//     committed yet; it lasts until that transaction ends, and then its row is used.
//     Whoever is waited for is past this place, and takes only locks that follow it
//     from then on; whoever waits holds only locks that precede it, and its own
//     advisories, which sort before the one it waits for. Two commits that bring the
//     same new advisories therefore run one after the other where they meet and never
//     wait for each other, and commits whose advisories are stored do not meet at all.
//  6. The triage lock: shared by a transaction that assesses, exclusive for one that
//     creates or revokes a rescoring or puts a triage policy in force. A transaction
//     that takes it exclusively holds none of the locks 1 to 5; it then writes
//     rescorings and the setting that names the policy in force.
//  7. First discoveries (finding_lineage), in the order of their keys.
//  8. Assessments, in the order of resource and finding.
//  9. Summaries of resources (resource_summaries): the rows of the usages whose
//     assessments the transaction wrote, in the order of resource, finding type and
//     datasource. Whatever assesses takes them itself, with one statement, after its
//     last assessment is written and before anything below.
//  10. States to write back (source_writebacks): the rows of the findings the
//     transaction assessed whose source the triage policy writes decisions back to, in
//     the order of the finding ids. Whatever assesses takes them itself, after the
//     summaries; [Queries.RecordWritebacks] takes the rows of the states it records as
//     its first lock.
//  11. The write-back lock: shared by a transaction that enqueues write-back tasks for
//     states that became pending, or ends a failed one that has nothing left to write
//     (whatever assesses, [Queries.RecordWritebacks], the transaction that puts a
//     triage policy in force).
//  12. Tasks of the write-back lane ([Queries.ClaimWriteback],
//     [Queries.RecordWritebacks] and the store itself when a state becomes pending), in
//     the order of scanner and artifact. Of the two tasks a scanner can have for an
//     artifact, a transaction that deals with both takes the write-back task first.
//     The statement that removes failed tasks which have nothing left to write comes
//     after the one that asks for tasks, and waits for nobody: a task whose row
//     another transaction holds is skipped.
//  13. Tasks of the work queue that scan or resolve ([Queries.Enqueue], [Queries.Fail],
//     [Queries.Release], [Queries.FinishTask] and the others that change a task). A
//     statement that touches several tasks does so in the order of scanner and artifact.
//     So does [Queries.CommitScan] when it asks for the tasks of the scanners that read
//     the inventory it stored (CommitScanParams.Readers): the tasks of the scanners
//     that sort before the scanner of the report, then the task the commit ends, then
//     the others.
//  14. Operations ([Queries.AdvanceOperation], [Queries.FinishOperation]).
//  15. The lock that orders summary revisions ([Queries.SaveSummary],
//     [Queries.FinishExpansion]).
//  16. The marks of stale summaries, in the order of the policy ids.
//
// The store sees to the last step itself. Whatever a transaction does that makes policy
// summaries stale (see Summaries below) is collected, and the marks are written by one
// statement when the transaction commits: after everything else, once, in one order.
// (A report that [Queries.CommitScan] commits on the [Store] for a task writes them with
// the statement that ends the task, which is the last one of that transaction.)
//
// One lock comes before all of these, for the few transactions that take it: the lock
// of the scanner declarations. A scanner that declares for the first time what it
// scans, or something else than before, changes which scans every scan policy needs.
// [Store.RecordScannerDeclaration] takes the lock exclusively for that, counts the
// revision of the declarations up and makes every policy due for expansion; it holds
// the record of the scanner, then the rows of the policies, and nothing else, so
// nothing that holds a policy waits for it. A transaction that records what was planned
// from the declarations takes the lock shared, as its first statement:
// [Queries.FinishExpansion], which keeps the policy due when the expansion planned with
// declarations that are outdated by then, and a transaction that enqueues tasks
// outside an expansion ([Queries.HoldScannerDeclarations]). Either such a transaction
// is over before the declaration is recorded, and the expansions the declaration makes
// due see what it wrote; or it starts after, and sees the new revision.
//
// [Store.SetScannerWriteback], which records whether decisions are written back through
// a scanner, likewise takes the write-back lock exclusively as its first lock, then the
// record and the tasks of the scanner's write-back lane, and nothing else: either a
// transaction that enqueues write-back tasks is over before it, and it sees the states
// that transaction left pending; or that transaction starts after, and sees the record.
//
// For a caller that combines methods in a transaction the order means:
//
//   - [Queries.SetPolicyResources] comes first, resources are upserted next, then
//     [Queries.Reassess] is called once with everything there is to assess (the usages
//     that were linked to an artifact, and those whose link was taken away: their
//     assessments from the artifact they were are brought to an end, each with its
//     event, and the summaries of the usages and the states to write back follow in
//     the same transaction), and tasks are enqueued after that.
//     [Queries.FinishExpansion] has a transaction of its own.
//   - [Queries.RecordScan] comes before the call that releases, fails or finishes the
//     task of the scan.
//   - Several resources are upserted, and several tasks enqueued, in a stable order.
//     Findings for several artifacts are passed to one call of [Queries.UpsertFindings].
//
// Statements that select work to claim, [Queries.ReapExpired] and the media type
// [Queries.LinkArtifact] records skip rows that are locked and wait for nobody. Rows of
// the settings, of rate limits, of users and their login state and of the legacy
// metadata are written by single statements that take no other lock; the one exception
// is the declaration of a scanner that changes what is scanned, see above.
//
// The order is exact between the kinds of lock, and within a kind for the rows one
// statement writes. A transaction that assesses more pairs than one batch
// ([ReassessBatchSize]) writes discoveries and assessments batch by batch, each batch in
// order; two such transactions for different artifacts of one lineage can still meet in
// opposite order. A transaction that assesses more than once takes the summaries of
// resources and the states to write back each time: in order each time, but not over
// all of them. A transaction that stores findings more than once inserts advisories each
// time, and one that commits more than one report takes the documents of its evidence
// each time: in order each time, but not over all of them. And a caller can
// break the order. For these cases, and for nothing else, [Store.InTx] and every method
// that begins a transaction of its own run a transaction again that PostgreSQL ended as
// the victim of a deadlock, a bounded number of times: a deadlock costs time and is
// logged, but it does not lose a scan report.
//
// # Findings and assessments
//
// A finding is a fact about an artifact ([Queries.CommitScan], [Queries.UpsertFindings]).
// An assessment is the effective state of a finding in one usage of that artifact: what
// the triage policy in force makes of the finding, the rescorings that apply and the
// assessment of the finding's source. The store keeps it materialised and brings it up to
// date whenever one of those changes ([Queries.Reassess]); it decides nothing itself.
// Categorisation, precedence of rescorings, due dates, keys and subjects come from the
// triage library, and what the store selects with SQL only narrows what triage is asked
// about.
//
// The data of a vulnerability is kept in two places. What describes the occurrence (the
// package, its version, its package URL, whatever else the source says about this one
// occurrence) is the row of the finding. What describes the vulnerability itself (its
// id and aliases, summary, recommendation, URLs, score, vector, severity literal and
// rating source) is an advisory: one row per datasource, id and content, which the
// findings of every artifact with that advisory reference ([SplitFinding] is the
// division). The subjects rescorings match a finding on, ids and aliases included, and
// the subject discovery dates are kept by stay with the finding. Whatever reads a
// finding gets its data in one piece, as its source reported it ([Finding.Data]): every
// member with the value it was stored with, in an order that says nothing. The division
// is not visible outside the store. A read fetches the advisory of each finding by its
// row and puts the two parts together in the process, which costs the database no more
// than reading the data in one piece did; what is assessed decodes an advisory once
// for all the findings that reference it.
//
// An advisory is addressed by its content and never changed. A source that reports
// another text or another score for a vulnerability creates another advisory, and a
// finding references it from the moment the report of its own artifact that says so is
// committed: that is a change of the finding, with its event, which holds the data as
// it was. The findings of other artifacts keep the advisory their last report named
// until their own next report is committed, so no commit assesses the findings of
// another artifact. Findings of other types have no advisory.
//
// Every assessment stores the hash of the triage policy it was made under. For open
// assessments that is the policy in force, once the activation that put it in force has
// finished. An assessment that was brought to an end (state "resolved": the finding is
// resolved, no longer reported under the policy, or of an artifact the usage no longer
// is) keeps the values it had when it was last open, the hash included; it is not
// assessed again.
//
// What the open assessments of a usage add up to, per finding type and datasource, is
// kept beside them ([SummaryRow], table resource_summaries): how many there are, how many
// of them need something done, the worst effective categorisation and the earliest due
// date. Lists of resources, resource reports and policy summaries read those rows and
// aggregate nothing. The rows are not counted up and down: a transaction that wrote
// assessments locks the rows of the usages concerned and adds them up again from the
// assessments, before it commits. A row therefore always says what the committed
// assessments say, whatever was assessed at the same time. A row whose last open
// assessment ended is kept with zero counts, which readers leave out: no summary row is
// deleted. Each row also counts the runs that wrote an assessment of its group
// (revision), whatever became of the counts: a rescoring that changes neither a count
// nor the worst severity is still another assessment for whoever reads the findings.
// A resource report turns these counts, the last scan of each scanner that reported
// something new and the count of changes to the findings of the artifact that no scan
// made (artifacts.revision) into one revision ([PolicyResource.Revision]): a client
// that has read the findings of a usage reads them again only when it differs. The rows
// also say which finding types a datasource ever had an assessed finding of
// ([Queries.SummarisedTypes]): that is what is known about a scanner that only pushes
// its reports and declares nothing.
//
// # Write-back
//
// Some sources keep a triage state of their own for every finding, which a scan
// reports as the external assessment of the finding. When the triage policy in force
// says so (triage.WritebackSource), decisions made here are written back to such a
// source. A source holds one state per finding of an artifact, whoever uses the
// artifact: the store therefore keeps, per finding of such a source, the one state the
// source is to hold ([SourceWriteback], table source_writebacks). It is a decision only
// when every usage of the artifact, of every tenant, has the finding rescored to the
// same status of the source, and the state of a finding nobody decided about in every
// other case; triage.Policy.WritebackFor is the rule, and the store only reads the
// assessments for it. That is what keeps the decision of one tenant from reaching
// another tenant through the source.
//
// Like the summaries of resources, the states are not kept in step with each
// assessment: whatever assessed a finding in a usage locks the row of the finding and
// works the state out again from the assessments of all usages, in the same
// transaction. A rescoring that is created or revoked, a usage that is linked to the
// artifact or loses its link, a finding that is resolved or reported again and a triage
// policy that is put in force all assess, and so all of them bring the states up to
// date. A row is written only when the state changes. Without a policy that writes
// back, nothing of this runs and no row exists.
//
// A state is written to the source when it changes, and only then: the store never
// writes again because the source says something else, for example after a person
// changed the state there. A state that changes to something else than what was written
// last is pending; a finding nothing was ever written for is not set back to
// undecided. For every scanner and artifact with a pending state the store enqueues a
// task of the scanner's write-back lane ([TaskWriteback]), provided that decisions are
// written back through the scanner at all: that the scanner declares it and the
// configuration of the service enables it is what the processes of the service record
// ([Store.SetScannerWriteback]); the store reads no configuration. Three things
// therefore have to hold for a write: the policy maps decisions for the source, the
// scanner is switched on, and the state changed.
//
// The lane is the scanner's second one, beside its scans: one write-back task per
// scanner and artifact, never merged with a content or match task of the two, claimed
// with [Queries.ClaimWriteback] and never with [Queries.Claim], counted in no summary
// of a scan policy and in no re-match wave. The worker that holds such a task reads the
// pending states of the artifact with what the scanner needs to find the findings
// ([Queries.PendingWritebacks]), has the scanner write them, and records what became of
// each ([Queries.RecordWritebacks]): written and unchanged states are what was written
// last from then on, a finding the source does not hold is recorded and not tried
// again, a failure stays pending for the next attempt. A task that waits for its next
// attempt is due at once when a state of its artifact becomes pending meanwhile; the
// attempts it used stay counted. A task that failed for good stays in the queue as
// failed while what it could not write is still to be written, and starts over when a
// state of its artifact becomes pending. When the states of its artifact change back to
// what was written last, or to undecided where nothing was ever written, so that
// nothing is pending for the scanner and the artifact any more, the transaction that
// changes the last of them removes the failed task: nothing would ever revive it. (A
// task that fails in the very moment the states change back can still be left behind
// as failed; the next change of a state of its artifact deals with it.) After a write
// the artifact is read again from the scanner (a match task with the cause
// [CauseWriteback]), so that
// what the source says now arrives as the external assessment of the finding. What was
// written is in the history as a source_writeback.written event about the finding and
// its artifact. A change of the desired state has no event of its own: it follows from
// the assessments, whose changes are in the history.
//
// # Summaries
//
// The summary of a scan policy says what was found for the resources it selects and how
// far their scans are. It is computed by a summariser outside the store and kept on the
// policy. The store keeps track of which summaries are out of date. A method marks the
// summaries of the policies concerned when it changes what a summary shows:
//
//   - an assessment changes ([Queries.Reassess] and everything that assesses);
//   - a scan is recorded for an artifact, also one whose report changed nothing
//     ([Queries.CommitScan], [Queries.RecordScan]);
//   - a task is enqueued, revived, fails, is finished or deleted ([Queries.Enqueue],
//     [Queries.EnqueueMatchForScanner], [Queries.Retry], [Queries.Fail],
//     [Queries.FinishTask], [Queries.DeleteTasks]);
//   - a resource is linked to another artifact, or the references of a policy start or
//     end ([Queries.UpsertResource], [Queries.LinkArtifact],
//     [Queries.SetPolicyResources]), or an expansion ends ([Queries.FinishExpansion]).
//
// A task that only moves between pending, running and waiting marks nothing: summaries
// are exact about the tasks that are open and those that failed, and about how the open
// ones split up only as of the last mark.
//
// The counts of a summary are counts of resources, not of scans or tasks: a task of an
// artifact that several resources of the policy use counts once for each of them.
// [Queries.PolicySummary] returns one [PolicyUsage] per resource with everything the
// counts need, and the usage says how it counts: scanned when the last scan of at least
// one scanner succeeded for its artifact ([PolicyUsage.Scanned]); pending when a task of
// its artifact, or the task resolving a resource without digest, is pending, running or
// waiting ([PolicyUsage.Pending]); failed when such a task has failed
// ([PolicyUsage.Failed]). A resource can be scanned, pending and failed at once. The sum
// of TasksPending and TasksRunning over the usages is not the pending count.
//
// A mark is written in the transaction of the change, so it is never visible before the
// change is. The summariser claims dirty summaries for a lease ([Queries.ClaimDirty]),
// computes them without holding any lock or transaction ([Queries.PolicySummary]) and
// saves each with the number of its claim ([Queries.SaveSummary]). Marks and claims are
// numbered by one sequence: a mark that was set after the claim survives the save, and
// the policy stays dirty until a summary was computed after its last change. A claim
// also remembers the generation the policy was last expanded at when the claim was
// made, and the save stores it with the summary ([Policy.SummaryGeneration]): the
// summary was computed after that expansion, so it counts the selection of that
// generation or a later one, and a reader that waits for the summary of a changed spec
// waits for this number to reach the generation.
//
// A summary counts, and not every change of a resource changes a count: a rescoring
// from one open severity to another that is not the worst, another due date, other text
// of a finding. Whoever follows the summary revisions of the policies
// ([PolicyFilter.SinceRevision]) is to learn of those as well. So the save also reads
// the digest of the revisions of the usages the policy selects ([ResourcesDigest],
// [UsageState]) and gives the policy a new revision when the digest is another one than
// the stored one, whatever the summary says. For that, everything that changes a
// [UsageState] marks the summaries of the policies that select the usage, also where no
// count can change: findings that are changed without a report, a reference of another
// policy to the usage that starts or ends, another reason for a usage not to be linked.
// What a revision of a resource leaves out, the digest leaves out: a re-match that
// reports what was reported before gives no new digest. (It still gives the summary
// another time of the last scan.)
//
// The comparison is one of two states, the one of the save before and the present one:
// a usage that changed and changed back between two saves gave no new revision in
// between and gives none afterwards.
//
// # Evidence
//
// What a scanner delivered is kept as the evidence of the scan it delivered it for: the
// report in the form of the scanner contract, in its canonical form ([ReportEvidence]
// says what that is), which is the answer of a scanner service of this module byte for
// byte, and the same content in one notation for any other scanner. A report a scanner
// pushes is evidence like one the service asked for. Findings are derived from the
// report; the evidence is what they can be checked against.
//
// A document of evidence is addressed by its content, the SHA-256 of its bytes, stored
// compressed and stored once, whichever scans deliver it. The SBOM documents a report
// carries are documents of their own, which the stored report names by their digests:
// an SBOM is often larger than the rest of the report, and as a document of its own it
// is stored once for all reports that carry it. The digest of a report is that of the
// whole report, with its SBOM documents in place, and reading the evidence of a scan
// ([Queries.ScanEvidence], [Queries.WriteEvidence]) gives that one document. The SBOMs
// that scans are matched against (artifact_sboms, [Queries.PutSBOM]) are kept apart from
// this: they are what is known about the artifact now and are replaced, where evidence
// is what was delivered then.
//
// A commit keeps evidence when it is given some ([CommitScanParams.Evidence]) and its
// report says something else than the report before it (another triage.ReportHash; the
// first report, a partial one and the one after a failure always do). The scan then
// references the evidence as its own ([Scan.EvidenceDigest], [Scan.EvidenceScanID]),
// the scan state of the artifact names it, and the history records it
// ([EventScanEvidence]). A report that says what the one before it said, the steady
// state of every re-match, differs from it in its times at most: nothing is stored for
// it, and its scan references the evidence of the scan that last said something else,
// which is what its findings are derived from. The row of the scan says whose evidence
// that is, and has the times and the database state of its own scan as before. A scan
// that failed or was skipped, and uploaded scan information, have no evidence.
//
// # What is never deleted
//
// Rows are deleted from the work queue (scan_tasks), from the two tables of login
// state (oidc_flows, refresh_tokens), and from the evidence by its retention, nowhere
// else. Everything that describes what was scanned, found and decided stays; "gone" is
// a timestamp (ended, resolved, revoked, deleted). The states to write back are kept as
// well, also those of a source the policy in force no longer writes to, and so are
// advisories, also those no finding references any more. Retention is explicit and of
// two kinds: the dropping of whole monthly partitions of the scan and event history
// ([Store.DropExpiredPartitions]), and the removal of evidence that is older than its
// retention and that neither a scan of the history nor the scan state of an artifact
// references any more ([Store.SweepEvidence]). Evidence therefore goes after the scans
// that delivered and referenced it are dropped and a later report has taken its place;
// the evidence of what is still the last report of an artifact stays. No call of an API
// removes evidence. With no retention configured nothing of either is removed.
//
// # Tenants
//
// A usage, that is a row of the resources, belongs to exactly one tenant: the same
// resource of the same component version that scan policies of two tenants select is
// two usages ([Resource.Tenant], part of what a usage is unique by). Whoever creates or
// looks a usage up by its coordinates therefore names the tenant
// ([Queries.UpsertResource], [Queries.UpsertUploadResource], the Tenant of the filters):
// an expansion that of its policy, an upload the one it names, an import the empty one.
// The empty tenant is a tenant like the others for usages and policies. A policy selects
// usages of its own tenant only ([Queries.SetPolicyResources] refuses others with
// [ErrOtherTenant]); two policies of one tenant that select the same resource share its
// usage. The tenant of a usage and of a policy never changes.
//
// What is the tenant's own, per usage: its assessments, the summaries of them
// (resource_summaries), and the events about them, which carry the tenant of the usage.
// What is shared is everything of the artifact: its scan state and scans with their
// evidence, its SBOMs, its findings, what their source says about them and what it is to
// hold (which is decided over the usages of every tenant, see Write-back), and its
// tasks. An artifact is scanned once however many tenants use it, and a report is
// assessed for every usage of the
// artifact, of every tenant ([Queries.ArtifactTenants] names them: who a write to what
// belongs to the artifact concerns). First discoveries (finding_lineage) are kept by the
// lineage of a usage, which has no tenant: a finding that was discovered for a resource
// in one tenant, or imported, has that discovery date for the same resource in every
// tenant. An artifact that only stands for an upload without digest ([UploadDigest]) is
// per tenant: nothing says that two tenants mean the same content. Advisories have no
// tenant either. A row is shared by whoever reports exactly its content, and it is read
// through a finding only, by who may read that finding: nobody learns from the store
// that another tenant has a finding with the same advisory.
//
// A rescoring of a tenant can apply to the usages of that tenant only; a rescoring of
// the empty tenant can apply to the usages of every tenant. The store narrows the
// candidates of a usage to those two kinds and leaves the decision to triage.
//
// A read shows what its [Tenants] may see: a usage, its assessments and the events about
// it by the tenant of the usage, whatever policy references it or once did; what belongs
// to an artifact (scans and their evidence, tasks, the events of its findings) when a
// usage of the artifact is seen, where a task that resolves a resource is seen with
// that resource; a policy by
// its tenant; a rescoring by its tenant, and one of the empty tenant whenever any tenant
// is seen, because it decides the findings of all of them. A caller that reads for a
// principal with a reading role asks for the rescorings of the empty tenant and the
// events about them whatever tenant is seen (RescoringFilter.ServiceWide,
// EventFilter.ServiceWide). [Queries.ListTenants] names the tenants there are: those of
// policies, of usages and of rescorings.
//
// # Values
//
// Every time the store returns is in UTC. A column that can be NULL is a pointer in the
// row types when the absence means something of its own (a time that was never set, a
// task without artifact), and the zero value otherwise (texts such as an error message).
// JSON columns whose shape belongs to another package (a policy's spec, a summary, event
// data) are raw [jsontext.Value]s; the store neither reads nor checks them.
//
// Lists are paged by a [Page] and return the token of the next page; the token is opaque,
// bound to the list and its order, and empty after the last page. What a list shows is
// restricted by [Tenants].
//
// The package uses no Kubernetes API, and nothing waits for the database to announce a
// change: processes poll.
package store
