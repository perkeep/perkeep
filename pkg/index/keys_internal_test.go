/*
Copyright 2026 The Perkeep Authors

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
	"net/url"
	"testing"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
)

type keyNamedString string

func (keyNamedString) String() string { return "stringer" }

type keyStringer struct{}

func (keyStringer) String() string { return "stringer" }

func TestKeyBuild(t *testing.T) {
	ref := blob.MustParse("sha224-d14a028c2a3a2bc9476102bb288234c415a2b01f828ea62ac5b3e42f")
	pn := blob.MustParse("sha224-a794846212ff67acdd00c6b90eee492baf674d41da8a621d2e8042dd")
	date := "2026-01-02T03:04:05Z"
	escaped := url.QueryEscape

	for _, tt := range []struct {
		name string
		got  string
		want string
	}{
		{"prefix", keyPermanodeClaim.Prefix(pn, "KEY"), "claim|" + pn.String() + "|KEY|"},
		{"claim key", keyPermanodeClaim.Key(pn, "KEY", date, ref), "claim|" + pn.String() + "|KEY|" + date + "|" + ref.String()},
		{"claim val", keyPermanodeClaim.Val(schema.ClaimType("set-attribute"), "title", "hello world", ref),
			escaped("set-attribute") + "|" + escaped("title") + "|" + escaped("hello world") + "|" + ref.String()},
		{"recent", keyRecentPermanode.Key("KEY", date, ref), "recpn|KEY|" + reverseTimeString(date) + "|" + ref.String()},
		{"file info key", keyFileInfo.Key(ref), "fileinfo|" + ref.String()},
		{"file info key string", keyFileInfo.Key(ref.String()), "fileinfo|" + ref.String()},
		{"file info val", keyFileInfo.Val(42, "a b+c.txt", "text/plain", ref),
			"42|" + escaped("a b+c.txt") + "|" + escaped("text/plain") + "|" + ref.String()},
		{"invalid ref", keyFileInfo.Key(blob.Ref{}), "fileinfo|"},
		{"camli type", keyStaticDirChild.Key(ref, schema.CamliType("file")), "dirchild|" + ref.String() + "|file"},
		{"named string", (&keyType{name: "k", keyParts: []part{{typ: typeStr}}}).Key(keyNamedString("plain")), "k|plain"},
		{"stringer", (&keyType{name: "k", keyParts: []part{{typ: typeStr}}}).Key(keyStringer{}), "k|stringer"},
		{"ints", (&keyType{name: "k", valParts: []part{{typ: typeIntStr}, {typ: typeIntStr}, {typ: typeIntStr}}}).Val(int(1), int64(2), uint64(3)), "1|2|3"},
		{"stringer default", (&keyType{name: "k", keyParts: []part{{typ: typeTime}}}).Key(keyStringer{}), "k|stringer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %q; want %q", tt.got, tt.want)
			}
		})
	}
}

func TestKeyBuildPanics(t *testing.T) {
	one := &keyType{name: "k", keyParts: []part{{typ: typeIntStr}}, valParts: []part{{typ: typeIntStr}}}
	for _, tt := range []struct {
		name string
		fn   func()
	}{
		{"key too few", func() { one.Key() }},
		{"key too many", func() { one.Key(1, 2) }},
		{"prefix too many", func() { one.Prefix(1, 2) }},
		{"val too few", func() { one.Val() }},
		{"bad int", func() { one.Key(int32(1)) }},
		{"bad time", func() { (&keyType{name: "k", keyParts: []part{{typ: typeReverseTime}}}).Key("not-a-time") }},
		{"bad time separator", func() { (&keyType{name: "k", keyParts: []part{{typ: typeReverseTime}}}).Key("2011-01-23X05:23:12") }},
		{"bad date separator", func() { (&keyType{name: "k", keyParts: []part{{typ: typeReverseTime}}}).Key("2011x01-23T05:23:12") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("did not panic")
				}
			}()
			tt.fn()
		})
	}
}

func TestKeyBuildAllocs(t *testing.T) {
	ref := blob.MustParse("sha224-d14a028c2a3a2bc9476102bb288234c415a2b01f828ea62ac5b3e42f")
	date := "2026-01-02T03:04:05Z"
	for _, tt := range []struct {
		name string
		fn   func() string
		want float64
	}{
		{"prefix", func() string { return keyFileInfo.Prefix() }, 1},
		{"claim key", func() string { return keyPermanodeClaim.Key(ref, "KEY", date, ref) }, 3},
		{"claim val", func() string { return keyPermanodeClaim.Val(schema.SetAttributeClaim, "title", "hello world", ref) }, 2},
		{"file info val", func() string { return keyFileInfo.Val(42, "a b+c.txt", "text/plain", ref) }, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := testing.AllocsPerRun(100, func() { _ = tt.fn() })
			if got > tt.want {
				t.Errorf("allocs = %v; want <= %v", got, tt.want)
			}
		})
	}
}

func BenchmarkKeyBuild(b *testing.B) {
	ref := blob.MustParse("sha224-d14a028c2a3a2bc9476102bb288234c415a2b01f828ea62ac5b3e42f")
	date := "2026-01-02T03:04:05Z"
	for _, tt := range []struct {
		name string
		fn   func() string
	}{
		{"Prefix", func() string { return keyFileInfo.Prefix() }},
		{"Key", func() string { return keyPermanodeClaim.Key(ref, "KEY", date, ref) }},
		{"Val", func() string { return keyPermanodeClaim.Val(schema.SetAttributeClaim, "title", "hello world", ref) }},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = tt.fn()
			}
		})
	}
}
