// Package benchdata generates the fixtures of the scan benchmarks and conformance tests.
//
// Everything is generated deterministically (seed 1) at the time it is needed, so that no
// large fixture is committed and two runs measure the same input.
package benchdata
