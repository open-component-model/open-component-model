// Package clitool is what scanner drivers that run a command-line tool have in common:
// laying a scan target out on disk as the units the tool is run on ([Units]), running
// the tool ([Run]) and turning its CycloneDX output into a result ([CycloneDXResult]).
//
// A driver built on it looks the same for every tool:
//
//	units, cleanup, err := clitool.Units(ctx, req.Target, tempDir)
//	defer cleanup()
//	for _, unit := range units {
//		unit.Activate()
//		stdout, err := clitool.Run(ctx, timeout, env, binary, argsFor(unit)...)
//		result, unrated, err := clitool.CycloneDXResult(unit, stdout)
//	}
package clitool
