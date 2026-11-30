// Package spdx reads the licences out of SPDX 2 JSON documents, the form in which
// build tools attach SBOMs to images.
//
// It reads only what it needs and holds no SPDX model: a document is processed as a
// stream.
package spdx
