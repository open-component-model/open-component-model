// Package sarif reads and writes SARIF 2.1.0, the Static Analysis Results Interchange
// Format of OASIS: the format static analysis tools report in, and the one code scanning
// services take results in.
//
// It holds the part of the SARIF model that carries findings: runs, the tool and its
// rules, results with their locations, fingerprints and suppressions, and the
// notifications of a run. [Read] and [Log.Write] are the format; [Report] turns the
// results of a log into the findings of a scan report, so that what another tool found
// can be recorded like the report of a scanner.
package sarif
