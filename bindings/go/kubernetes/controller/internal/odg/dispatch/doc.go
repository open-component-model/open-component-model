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
//   - the scan failed: a failed scan is recorded and the task goes back with a growing
//     delay, or stays failed after the last attempt, or at once when another attempt
//     cannot end differently (a report the store refuses for what it says, for one).
//
// The content of an artifact is fetched through one of its usages, and only through one
// whose tenant may read where the content is (ocmaccess.Client.For): without such a
// usage the scan is skipped with that reason, and a resource whose digest was to be
// found out is not linked.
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
