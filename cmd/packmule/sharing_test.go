package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestSharingProfile(t *testing.T) {
	var out bytes.Buffer
	if code, err := run([]string{"disable-sharing", "--print"}, &out, io.Discard); err != nil || code != 0 {
		t.Fatalf("print: %d %v", code, err)
	}
	var doc struct {
		XMLName xml.Name `xml:"plist"`
	}
	if err := xml.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"allowActivityContinuation", "allowUniversalControl", "allowAirDrop"} {
		if !strings.Contains(out.String(), "<key>"+key+"</key><false/>") {
			t.Errorf("missing restriction %s", key)
		}
	}
	if strings.Count(out.String(), "<false/>") != 3 {
		t.Fatal("unexpected extra restrictions")
	}
}
