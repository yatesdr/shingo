package engine

import "strings"

// plc_tag_derive.go — tag paths derived from a process's counter tag under the
// MES struct convention: a per-process struct holds the counters and the part
// identity side by side, so the one configured counter_tag_name names the rest
// and nobody types each tag.
//
//	MES_Press_A1.Prod_Counter_01
//	MES_Press_A1.CATID_01
//
// A tag with no struct around it (an SLC press counting in a data-file alias)
// yields no prefix, which its callers (identityTagOf, the slot watch, the
// station counters) read as no struct.

// deriveProcessTagPrefix strips the leaf segment from a fully-qualified
// PLC tag name, returning the parent struct path. Returns the empty
// string when the tag has no dot (no parent struct) or is empty.
//
// Example: "MES_Press_A1.Prod_Counter_01" →
//
//	"MES_Press_A1"
func deriveProcessTagPrefix(tagName string) string {
	if idx := strings.LastIndex(tagName, "."); idx > 0 {
		return tagName[:idx]
	}
	return ""
}

// deriveIdentityTag returns the CATID_0N part-identity tag path under the same
// parent struct as the supplied counter tag, where _0N is the counter leaf's
// index: an output counted on Prod_Counter_02 is identified by CATID_02. A leaf
// with no _NN index reads the first slot, CATID_01. Returns empty when the
// input has no parent struct. The CATID monitor reads the tag it names
// (identityTagOf) for the wrong-part guard.
//
// Example: "MES_Press_A1.Prod_Counter_02" →
//
//	"MES_Press_A1.CATID_02"
func deriveIdentityTag(counterTagName string) string {
	prefix := deriveProcessTagPrefix(counterTagName)
	if prefix == "" {
		return ""
	}
	return prefix + ".CATID_" + counterLeafIndex(counterTagName[len(prefix)+1:])
}

// counterLeafIndex returns the digits after a leaf's last underscore ("02" for
// Prod_Counter_02), or "01" when the leaf carries no such index.
func counterLeafIndex(leaf string) string {
	i := strings.LastIndex(leaf, "_")
	if i < 0 || i == len(leaf)-1 {
		return "01"
	}
	for _, r := range leaf[i+1:] {
		if r < '0' || r > '9' {
			return "01"
		}
	}
	return leaf[i+1:]
}
