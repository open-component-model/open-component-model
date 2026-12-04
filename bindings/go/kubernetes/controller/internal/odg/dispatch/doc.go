// Package dispatch is the dispatcher role of the Open Delivery Gear service: the workers
// that take tasks from the work queue, have a scanner service do the scan and commit
// what it reports.
//
// A process runs, per scanner, as many workers as the scanner's concurrency says, and a
// few more for the tasks that belong to no scanner (finding out the digest of a
// resource). A worker claims a task for a lease, extends the lease while it works, and
// ends the task in exactly one way:
//
//   - the report of the scan is committed (store.Queries.CommitScan), which ends the
//     task;
//   - the scanner accepted the scan for later: the task waits and is polled;
//   - there is nothing to scan for this scanner: a skipped scan is recorded and the
//     task ends;
//   - the scanner cannot take the scan now (busy, not ready, not reachable), a registry
//     host has no token left, or the process is stopping: the task goes back to the
//     queue and the attempt does not count;
//   - the scanner reads the SBOMs of another scanner, and that one has not scanned the
//     artifact yet: the task goes back to the queue, the attempt does not count, and
//     the task is due again when that scan has ended, whichever worker of whichever
//     process ends it (or, should that be missed, after two minutes);
//   - a match task has nothing to match: the task becomes a content task and goes back
//     to the queue at once (see below);
//   - the scan failed: a failed scan is recorded and the task goes back with a growing
//     delay, or stays failed after the last attempt, or at once when another attempt
//     cannot end differently (a report the store refuses for what it says, for one).
//
// The content of an artifact is fetched through one of its usages, and only through one
// whose tenant may read where the content is (ocmaccess.Client.For): without such a
// usage the scan is skipped with that reason, and a resource whose digest was to be
// found out is not linked.
//
// A scanner scans the content of an artifact once and stores the inventory it takes of
// it; every later scan matches that inventory again (a match task), without a registry.
// Two things send a match task back to the content:
//
//   - no SBOM is stored for the artifact;
//   - the inventory the scanner stored holds no component, and the scanner, in the
//     version it declares now, has not been asked about the content
//     (store.ArtifactScan.ContentVersion). A scan that succeeded and looked at nothing
//     leaves such an inventory, and matching it finds nothing for ever; so does a scan
//     of an artifact that holds nothing. Which of the two it is, only a scan of the
//     content tells: it is asked for once per version of the scanner, and what it comes
//     to stands until the scanner is another version. The size of an inventory is read
//     from beside the stored document, so a wave pays nothing for the question.
//
// A content scan that stores another inventory than the one that was there has the
// scanners that read the SBOMs of its scanner asked again, by the commit of its report
// (store.CommitScanParams.Readers): what they found, they found in the inventory that
// was replaced. A content scan can be asked for by hand for an artifact that was
// scanned (service.TriggerInput.Content); a match task that a worker has while content
// is asked for is worked off as the match it is, and runs once more as content.
// The details of a scan say how many components the inventory holds it was about
// (clitool.DetailComponents): the scanner says it for the content it scanned, the
// dispatcher for the stored SBOMs it handed over.
//
// A scanner the configuration enables write-back for (scan.config.ocm.software) has a
// second lane in the queue, with one more worker per process: the tasks that write the
// triage decisions that are pending for the findings of an artifact to the source of
// the scanner (store.TaskWriteback). The store asks for these tasks itself, whenever
// what a source is to hold changes. Such a task is no scan: it has no entry in the
// scan history, nothing waits for it as for a scan, and it ends in one of these ways:
//
//   - the scanner answered for every state, and its source took them all (written, held
//     already, or no such finding at the source, which is final): what became of each is
//     recorded (store.Queries.RecordWritebacks), which ends the task and asks for the
//     scan that reads back what the source holds now;
//   - the source did not take a state, or the request failed: that is recorded with the
//     findings, and the task goes back with the growing delay of a failed scan, or
//     stays failed after the last attempt with the reason. It is due at once when what
//     is to be written changes meanwhile;
//   - the scanner cannot take the request now, or the process is stopping: the task goes
//     back to the queue and the attempt does not count;
//   - the scanner says that it cannot write for the artifact: the task fails at once;
//   - the scanner says that it writes nothing back (any more): the task ends without a
//     failure, and what is pending waits until the scanner declares write-back again.
//
// A worker that loses its lease (it stalled, and the task was given to another worker)
// stops and writes nothing: the store checks the lease with every write as well. The
// answers a scanner gave to a write-back are the one exception: they are recorded
// whoever holds the task by then, because the source holds what was written.
//
// What is scanned is decided elsewhere: package scan turns a resource into a scan
// target, the scanner contract (scan/service) is how a scanner is asked, the triage
// library and the store turn a report into findings and assessments, and decide what
// is written back. The dispatcher connects them and decides what becomes of the task.
package dispatch
