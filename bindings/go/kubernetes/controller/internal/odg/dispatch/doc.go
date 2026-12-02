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
// A worker that loses its lease (it stalled, and the task was given to another worker)
// stops and writes nothing: the store checks the lease with every write as well.
//
// What is scanned is decided elsewhere: package scan turns a resource into a scan
// target, the scanner contract (scan/service) is how a scanner is asked, the triage
// library and the store turn a report into findings and assessments. The dispatcher
// connects them and decides what becomes of the task.
package dispatch
