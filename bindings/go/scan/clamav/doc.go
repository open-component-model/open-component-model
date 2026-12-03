// Package clamav scans for malware with ClamAV (https://www.clamav.net): a [Scanner]
// that runs the clamscan command-line tool on the files of an artifact and reports the
// files ClamAV has a signature for as findings of the type "finding/malware".
//
// # What is scanned
//
// The scanner takes content only: an OCI layout, an archive or a file. Of an OCI
// layout it scans every image, platform by platform, and of an image every layer by
// itself: the layer is unpacked and its files are scanned as they are in it. A file
// that a later layer removes or replaces is therefore still scanned and reported: it is
// shipped with the image. A layer that several images of the layout share is unpacked
// and scanned once, and what is found in it is reported for each of the platforms that
// have it. A layer that is no tar archive is scanned as the one file it is.
//
// All files of a scan are scanned by one run of clamscan. ClamAV unpacks the archives
// it knows inside the files it scans, within the limits of [Limits]. A file beyond a
// limit is never taken for clean: it is reported as not scanned, in the details of the
// report and as a finding of its own severity.
//
// The same holds for RAR archives when the ClamAV that is run cannot unpack them.
// ClamAV unpacks RAR archives with a module of a licence of its own (libclamunrar,
// UnRAR licence), which an installation may lack; the scanner image of Open Delivery
// Gear does. ClamAV then takes a RAR archive for clean without a word. The scanner asks
// clamscan whether it has the module, and without it reports every RAR archive among
// the scanned files as not scanned ([SignatureRARNotUnpacked]). It sees the archives
// that are files of the content only: a RAR archive inside of another archive, or
// appended to an executable that unpacks itself, goes unnoticed.
//
// What clamscan reports is checked against its own summary and against the files that
// are there: a scan in which clamscan left out a file for any other reason fails.
//
// # Findings
//
// There is one finding per file and signature. Its data has the shape of Open Delivery
// Gear's malware findings:
//
//	{
//	  "finding": {
//	    "filename":       "usr/bin/tool",       // path in the layer or archive
//	    "content_digest": "sha256:…",           // of the file
//	    "malware":        "Win.Test.EICAR_HDB-1",
//	    "context":        "sha256:…"            // digest of the layer, absent otherwise
//	  },
//	  "octets_count": 68,                        // size of the file
//	  "severity":     "found"
//	}
//
// The severity is [SeverityFound] for a signature and [SeverityScannerLimitation] for a
// file ClamAV did not scan to its end. A triage policy reports the findings whose
// severity is the id of one of its categorisations for "finding/malware"; the built-in
// policy has none, so that malware findings are recorded and not reported until the
// policy in force names them.
//
// The file of a finding is named by its path in the layer or in the archive, with
// forward slashes and without a leading "./". A file that is scanned as the one file it
// is, a file target or a layer that is no archive, is named by its digest. The layer
// is no part of what identifies a finding: the same file under the same name is one
// finding in every image that has it, whatever layer it is in.
//
// # Signatures
//
// The scanner needs the clamscan and freshclam executables and the signature database
// freshclam downloads. [Scanner.RefreshDB] downloads it, [Scanner.Run] keeps it fresh,
// and without a database ClamAV can load, or with one whose signatures are older than
// the maximum age, the scanner is not ready.
//
// Newer signatures do not make an earlier scan stale as far as the scanner declares
// it: its capabilities carry no database time, because a scan needs the content again,
// and that is downloaded only when a scan is due. The signatures a scan used are named
// in the details of its report.
package clamav
