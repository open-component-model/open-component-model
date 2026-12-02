// Package scheduler is the scheduler role of the Open Delivery Gear service: the loops
// that decide what is to be scanned and keep what the service shows of it up to date.
// It scans nothing itself; it writes tasks into the work queue, which the dispatcher
// role works off.
//
// The loops, each safe to run in any number of processes at once:
//
//   - Expansion turns a scan policy into resources and tasks: it claims a policy that
//     is due, reads the component versions it covers from their repository, records the
//     resources it selects and enqueues what they need (a task to find out a digest, a
//     first scan, a scan that is due again). A policy is claimed for a lease, so two
//     processes never expand it at the same time. The resources become usages of the
//     tenant of the policy, and everything is read as that tenant may read it: a
//     resource whose content is outside the repositories its tenant is allowed is
//     recorded and not linked to its artifact, gets no task and counts as failed in the
//     summary; the usage says why (its link error), and one that was linked before its
//     tenant was restricted loses the link, and with it the findings of the artifact.
//     Such an expansion has not failed. A policy that names no scanners is planned
//     with what the scanners declare to scan as that is kept for all processes of the
//     service, so also for a scanner that is down or has not answered this process. A
//     scanner that declares what it scans for the first time, or something else than
//     before, makes every policy due at once, through the store and whichever process
//     it tells; an expansion that planned without the declaration leaves its policy due.
//   - The re-match trigger notices that a scanner refreshed its vulnerability database
//     and starts a wave: a match task for every artifact the scanner has scanned. A
//     refreshed database that was recorded and never got its wave, because the process
//     that noticed it died, gets it from whichever process finds it that way. The
//     wave is an operation whose progress is tracked until its tasks are done or the
//     next wave supersedes it.
//   - The change-feed trigger asks the scanners that have one which artifacts changed
//     at their source and enqueues a match task for each.
//   - The summariser computes the summaries of the policies that were marked out of
//     date.
//   - Maintenance gives the tasks of workers that died back to the queue, removes
//     expired login state and creates and drops the partitions of the history.
//   - The operations runner runs triage policy activations, resuming one that another
//     process left unfinished.
//
// Every loop takes what it works on with a claim of the store or settles who acts with
// a compare-and-set there; none holds a transaction while it reads a registry or asks a
// scanner. What is decided by time is decided against the clock of the database
// wherever the store offers it.
//
// The rules about findings are not here: which scanners scan a resource is the
// registry's question to the triage policy and to what the scanners declare
// (scanners.Registry.Select), and what a task is for is package plan.
package scheduler
