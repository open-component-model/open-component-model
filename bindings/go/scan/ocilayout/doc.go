// Package ocilayout handles OCI image layouts for scanners: it unpacks a layout that
// arrives as a tar, lists the images in it and narrows it to one of them.
//
// Scanner tools take a layout as a directory and scan one image of it, whichever they
// consider first. A driver therefore calls [Extract] once, [Images] once, and [Select]
// before each run of its tool. The platform and the manifest digest of what was scanned
// come from [Image], never from the tool's output.
package ocilayout
