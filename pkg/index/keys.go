/*
Copyright 2011 The Perkeep Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package index

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/escape"
	"perkeep.org/pkg/schema"
)

// requiredSchemaVersion is incremented every time
// an index key type is added, changed, or removed.
// Version 4: EXIF tags + GPS
// Version 5: wholeRef added to keyFileInfo
// Version 6: EXIF tags keyed by directory and tag number; no Interoperability tags
// Version 7: ordered multi-claim children and collision-free secondary keys.
// Reindexing is required because earlier versions silently ignored multi claims.
// Version 8: media tags from Apple MakerNotes and QuickTime metadata; video locations
// Version 9: video sizes as media tags, and 3GPP and AVI video media tags.
// Version 10: HEIC files recognized by any of their HEVC brands, major or compatible.
// Version 11: digests of file contents (see DigestTypes).
// Version 12: QuickTime and MP4 videos' recording times in their file times.
// Version 13: JPEGs' EXIF from their first APP1 segment with EXIF, not their first APP1.
// Versions 7 to 9 are upgraded at startup, by addMediaTags, and then
// version 10 by addDigests, version 11 by addVideoTimes, and version 12
// by addJPEGEXIF.
const requiredSchemaVersion = 13

// type of key returns the identifier in k before the first ":" or "|".
// (Originally we packed keys by hand and there are a mix of styles)
func typeOfKey(k string) string {
	c := strings.Index(k, ":")
	p := strings.Index(k, "|")
	if c < 0 && p < 0 {
		return ""
	}
	if c < 0 {
		return k[:p]
	}
	if p < 0 {
		return k[:c]
	}
	min := c
	if p < min {
		min = p
	}
	return k[:min]
}

type keyType struct {
	name     string
	keyParts []part
	valParts []part
}

func (k *keyType) Prefix(args ...any) string {
	return k.build(true, true, k.keyParts, args...)
}

func (k *keyType) Key(args ...any) string {
	return k.build(false, true, k.keyParts, args...)
}

func (k *keyType) Val(args ...any) string {
	return k.build(false, false, k.valParts, args...)
}

// keyArgString returns arg as a string, accepting untyped and named string
// types as well as fmt.Stringer values.
func keyArgString(arg any) string {
	switch s := arg.(type) {
	case string:
		return s
	case schema.ClaimType:
		return string(s)
	case schema.CamliType:
		return string(s)
	}
	rv := reflect.ValueOf(arg)
	if rv.IsValid() && rv.Kind() == reflect.String {
		return rv.String()
	}
	return arg.(fmt.Stringer).String()
}

func (k *keyType) build(isPrefix, isKey bool, parts []part, args ...any) string {
	if !isPrefix && len(args) != len(parts) {
		panic("wrong number of arguments")
	}
	if len(args) > len(parts) {
		panic("too many arguments")
	}
	var stackBuf [256]byte
	buf := stackBuf[:0]
	if isKey {
		buf = append(buf, k.name...)
	}
	for i, arg := range args {
		if isKey || i > 0 {
			buf = append(buf, '|')
		}
		switch parts[i].typ {
		case typeIntStr:
			switch v := arg.(type) {
			case int:
				buf = strconv.AppendInt(buf, int64(v), 10)
			case int64:
				buf = strconv.AppendInt(buf, v, 10)
			case uint64:
				buf = strconv.AppendUint(buf, v, 10)
			default:
				panic("bogus int type")
			}
		case typeStr:
			buf = escape.QueryEscapeAppend(buf, keyArgString(arg))
		case typeRawStr:
			buf = append(buf, keyArgString(arg)...)
		case typeReverseTime:
			s := keyArgString(arg)
			const example = "2011-01-23T05:23:12"
			if len(s) < len(example) || s[4] != '-' && s[10] != 'T' {
				panic("doesn't look like a time: " + s)
			}
			buf = append(buf, 'r', 't')
			buf = appendReverseString(buf, s)
		case typeBlobRef:
			if br, ok := arg.(blob.Ref); ok {
				if br.Valid() {
					buf = br.AppendString(buf)
				}
				break
			}
			fallthrough
		default:
			if s, ok := arg.(string); ok {
				buf = append(buf, s...)
			} else {
				buf = append(buf, arg.(fmt.Stringer).String()...)
			}
		}
	}
	if isPrefix {
		buf = append(buf, '|')
	}
	return string(buf)
}

type part struct {
	name string
	typ  partType
}

type partType int

const (
	typeKeyId partType = iota // PGP key id
	typeTime
	typeReverseTime // time prepended with "rt" + each numeric digit reversed from '9'
	typeBlobRef
	typeStr    // URL-escaped
	typeIntStr // integer as string
	typeRawStr // not URL-escaped
)

var (
	// keySchemaVersion indexes the index schema version.
	keySchemaVersion = &keyType{
		"schemaversion",
		nil,
		[]part{
			{"version", typeIntStr},
		},
	}

	keyMissing = &keyType{
		"missing",
		[]part{
			{"have", typeBlobRef},
			{"needed", typeBlobRef},
		},
		[]part{
			{"1", typeStr},
		},
	}

	keySignerKeyID = &keyType{
		"signerkeyid",
		[]part{
			{"hashsum", typeBlobRef},
		},
		[]part{
			{"keyID", typeStr},
		},
	}

	// keyPermanodeClaim indexes when a permanode is modified (or deleted) by a claim.
	// It ties the affected permanode to the date of the modification, the responsible
	// claim, and the nature of the modification.
	keyPermanodeClaim = &keyType{
		"claim",
		[]part{
			{"permanode", typeBlobRef}, // modified permanode
			{"signer", typeKeyId},
			{"claimDate", typeTime},
			{"claim", typeBlobRef},
		},
		[]part{
			{"claimType", typeStr},
			{"attr", typeStr},
			{"value", typeStr},
			// And the signerRef, which seems redundant
			// with the signer keyId in the jey, but the
			// Claim struct needs this, and there's 1:m
			// for keyId:blobRef, so:
			{"signerRef", typeBlobRef},
		},
	}

	keyRecentPermanode = &keyType{
		"recpn",
		[]part{
			{"owner", typeKeyId},
			{"modtime", typeReverseTime},
			{"claim", typeBlobRef},
		},
		nil,
	}

	keyPathBackward = &keyType{
		"signertargetpath",
		[]part{
			{"signer", typeKeyId},
			{"target", typeBlobRef},
			{"claim", typeBlobRef}, // for key uniqueness
		},
		[]part{
			{"claimDate", typeTime},
			{"base", typeBlobRef},
			{"active", typeStr}, // 'Y', or 'N' for deleted
			{"suffix", typeStr},
		},
	}

	keyPathForward = &keyType{
		"path",
		[]part{
			{"signer", typeKeyId},
			{"base", typeBlobRef},
			{"suffix", typeStr},
			{"claimDate", typeReverseTime},
			{"claim", typeBlobRef}, // for key uniqueness
		},
		[]part{
			{"active", typeStr}, // 'Y', or 'N' for deleted
			{"target", typeBlobRef},
		},
	}

	keyWholeToFileRef = &keyType{
		"wholetofile",
		[]part{
			{"whole", typeBlobRef},
			{"schema", typeBlobRef}, // for key uniqueness
		},
		[]part{
			{"1", typeStr},
		},
	}

	keyFileInfo = &keyType{
		"fileinfo",
		[]part{
			{"file", typeBlobRef},
		},
		[]part{
			{"size", typeIntStr},
			{"filename", typeStr},
			{"mimetype", typeStr},
			{"whole", typeBlobRef},
		},
	}

	// keyFileDigests lists the digests of a file's contents, in the
	// order of DigestTypes, separated by "|".
	keyFileDigests = &keyType{
		"filedigests",
		[]part{
			{"wholeRef", typeBlobRef},
		},
		[]part{
			{"digests", typeRawStr},
		},
	}

	// keyDigestToWhole maps each digest in a keyFileDigests row
	// back to its wholeRef.
	keyDigestToWhole = &keyType{
		"digesttowhole",
		[]part{
			{"digest", typeRawStr},
			{"wholeRef", typeBlobRef}, // for key uniqueness
		},
		[]part{
			{"1", typeStr},
		},
	}

	keyFileTimes = &keyType{
		"filetimes",
		[]part{
			{"file", typeBlobRef},
		},
		[]part{
			// 0, 1, or 2 comma-separated types.Time3339
			// strings for creation/mod times. Oldest,
			// then newest. See FileInfo docs.
			{"time3339s", typeStr},
		},
	}

	keySignerAttrValue = &keyType{
		"signerattrvalue",
		[]part{
			{"signer", typeKeyId},
			{"attr", typeStr},
			{"value", typeStr},
			{"claimdate", typeReverseTime},
			{"claimref", typeBlobRef},
		},
		[]part{
			{"permanode", typeBlobRef},
		},
	}

	// keyDeleted indexes a claim that deletes an entity. It ties the deleted
	// entity to the date it was deleted, and to the deleter claim.
	keyDeleted = &keyType{
		"deleted",
		[]part{
			{"deleted", typeBlobRef}, // the deleted entity (a permanode or another claim)
			{"claimdate", typeReverseTime},
			{"deleter", typeBlobRef}, // the deleter claim blobref
		},
		nil,
	}

	// Given a blobref (permanode or static file or directory), provide a mapping
	// to potential parents (they may no longer be parents, in the case of permanodes).
	// In the case of permanodes, camliMember or camliContent constitutes a forward
	// edge.  In the case of static directories, the forward path is dir->static set->file,
	// and that's what's indexed here, inverted.
	keyEdgeBackward = &keyType{
		"edgeback",
		[]part{
			{"child", typeBlobRef},  // the edge target; thing we want to find parent(s) of
			{"parent", typeBlobRef}, // the parent / edge source (e.g. permanode blobref)
			// the blobref is the blob establishing the relationship
			// (for a permanode: the claim; for static: often same as parent)
			{"blobref", typeBlobRef},
		},
		[]part{
			{"parenttype", typeStr}, // either "permanode" or the camliType ("file", "static-set", etc)
			{"name", typeStr},       // the name, if static.
		},
	}

	// Width and height after any EXIF rotation.
	keyImageSize = &keyType{
		"imagesize",
		[]part{
			{"fileref", typeBlobRef}, // blobref of "file" schema blob
		},
		[]part{
			{"width", typeStr},
			{"height", typeStr},
		},
	}

	// child of a directory
	keyStaticDirChild = &keyType{
		"dirchild",
		[]part{
			{"dirref", typeBlobRef}, // blobref of "directory" schema blob
			{"child", typeStr},      // blobref of the child
		},
		[]part{
			{"1", typeStr},
		},
	}

	// Media attributes (e.g. ID3 tags). Uses generic terms like
	// "artist", "title", "album", etc.
	keyMediaTag = &keyType{
		"mediatag",
		[]part{
			{"wholeRef", typeBlobRef}, // wholeRef for song
			{"tag", typeStr},
		},
		[]part{
			{"value", typeStr},
		},
	}

	// EXIF tags. Directory IDs are defined by the exifIFD* constants.
	keyEXIFTag = &keyType{
		"exiftag",
		[]part{
			{"wholeRef", typeBlobRef}, // of entire file, not fileref
			{"dir", typeIntStr},       // directory type, not a byte offset
			{"tag", typeStr},          // uint16 tag number as hex: xxxx
		},
		[]part{
			{"type", typeStr},    // "int", "rat", "float", "string"
			{"n", typeIntStr},    // n components of type
			{"vals", typeRawStr}, // pipe-separated; rats are n/d. strings are URL-escaped.
		},
	}

	// Redundant version of keyEXIFTag. TODO: maybe get rid of this.
	// Easier to process as one row instead of 4, though.
	keyEXIFGPS = &keyType{
		"exifgps",
		[]part{
			{"wholeRef", typeBlobRef}, // of entire file, not fileref
		},
		[]part{
			{"lat", typeRawStr},
			{"long", typeRawStr},
		},
	}
)

func containsUnsafeRawStrByte(s string) bool {
	for _, r := range s {
		if r >= 'z' || r < ' ' {
			// pipe ('|) and non-ASCII are above 'z'.
			return true
		}
		if r == '%' || r == '+' {
			// Could be interpreted as URL-encoded
			return true
		}
	}
	return false
}

// appendClaimKeyParts appends the n key fields to base, accepting legacy keys
// and keys with an optional child ordinal. The ordinal is returned separately
// and is not appended, so callers only need capacity for n additional strings.
// On failure the original length and contents of base are preserved, but its
// spare capacity may have been overwritten.
func appendClaimKeyParts(base []string, k string, n int) (parts []string, index int, ok bool) {
	original := base
	if n < 1 {
		return base, 0, false
	}
	count := 0
	for part := range strings.SplitSeq(k, "|") {
		switch {
		case count < n:
			base = append(base, part)
		case count == n:
			var valid bool
			index, valid = parseClaimIndex(part)
			if !valid {
				return original, 0, false
			}
		default:
			return original, 0, false
		}
		count++
	}
	if count < n {
		return original, 0, false
	}
	return base, index, true
}

func parseClaimIndex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	const maxInt = int(^uint(0) >> 1)
	index := 0
	for i := range len(s) {
		digit := int(s[i]) - '0'
		if digit < 0 || digit > 9 || index > maxInt/10 || index == maxInt/10 && digit > maxInt%10 {
			return 0, false
		}
		index = index*10 + digit
	}
	return index, true
}
