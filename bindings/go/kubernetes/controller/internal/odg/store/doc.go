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
// package ([ErrNotFound], [ErrOperationActive], [ErrTenantConflict], [ErrLeaseLost],
// [ErrNotFailed], [ErrInvalidPageToken]) are the exception: they are detected without a
// failing statement, and the transaction stays usable after them.
//
// Transactions run at PostgreSQL's default isolation level, READ COMMITTED. Methods whose
// name starts with Claim select rows FOR UPDATE SKIP LOCKED: [Queries.Claim],
// [Queries.ClaimDuePolicy] and [Queries.ClaimOperation] change the row so that it stays
// claimed after the statement (a lease), [Queries.ClaimDirty] keeps the rows locked until
// the surrounding transaction ends and is therefore only useful on a Tx.
//
// A transaction that writes several rows of one table (resources of a component version,
// tasks) holds their row locks until it ends. Two such transactions that meet on the
// same rows in different order deadlock, and PostgreSQL ends one of them with an error.
// Callers avoid that by writing in a stable order, for example sorted by identity; the
// store does so itself wherever one statement touches several rows ([Queries.MarkDirty]).
//
// A few methods exist on [Store] alone, because they work with session state or change
// the schema and cannot take part in a caller's transaction: [Store.Migrate],
// [Store.EnsurePartitions], [Store.EnsurePartitionsRange] and
// [Store.DropExpiredPartitions].
//
// # What is never deleted
//
// Rows are deleted from the work queue (scan_tasks) and from the two tables of login
// state (oidc_flows, refresh_tokens), nowhere else. Everything that describes what was
// scanned, found and decided stays; "gone" is a timestamp (ended, resolved, revoked,
// deleted). Retention is the explicit dropping of whole monthly partitions of the scan
// and event history ([Store.DropExpiredPartitions]).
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
// bound to the list and its order, and empty after the last page.
//
// The package uses no Kubernetes API, and nothing waits for the database to announce a
// change: processes poll.
package store
