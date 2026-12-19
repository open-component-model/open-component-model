package portable

import (
	"encoding/binary"
)

// MetadataSectionName is the WebAssembly custom-section name under which a
// portable plugin carries its self-description (a JSON PortableCapabilities).
// The host reads this section at discovery WITHOUT executing the guest, so the
// trust/grant decision is made before any guest code runs. Plugin authors add
// the section post-build with llvm-objcopy or with AppendCustomSection (the
// latter is what OCM's own tests use; authors may copy it).
const MetadataSectionName = "ocm-plugin.metadata"

// AppendCustomSection returns module with a WebAssembly custom section (id 0)
// named name and carrying payload appended to it. Custom sections are ignored
// by WebAssembly semantics and may appear after all known sections, so
// appending one to a valid module yields a valid module.
//
// The section layout is, per the WebAssembly binary format:
//
//	0x00                       section id (custom)
//	uleb128(len(name_vec)+len(payload))  section size
//	uleb128(len(name)) name    the section name as a byte vector
//	payload                    arbitrary section contents
//
// This is the minimal encoder a plugin author needs; it is intentionally small
// enough to copy into a plugin's own build tooling as an alternative to
// llvm-objcopy.
func AppendCustomSection(module []byte, name string, payload []byte) []byte {
	var body []byte
	body = appendULEB128(body, uint64(len(name)))
	body = append(body, name...)
	body = append(body, payload...)

	out := make([]byte, 0, len(module)+1+binary.MaxVarintLen64+len(body))
	out = append(out, module...)
	out = append(out, 0x00) // custom section id
	out = appendULEB128(out, uint64(len(body)))
	out = append(out, body...)
	return out
}

// appendULEB128 appends the unsigned LEB128 encoding of v to b.
func appendULEB128(b []byte, v uint64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			c |= 0x80
		}
		b = append(b, c)
		if v == 0 {
			return b
		}
	}
}
