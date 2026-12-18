// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package localio

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestQuotePath(t *testing.T) {
	for _, test := range []struct {
		name, path, windows, posix string
	}{
		{"Windows path stays copyable", `C:\Users\me\docs\invoice 1.pdf.result.json`,
			`"C:\Users\me\docs\invoice 1.pdf.result.json"`, `'C:\Users\me\docs\invoice 1.pdf.result.json'`},
		{"POSIX path", "/tmp/a b.pdf", `"/tmp/a b.pdf"`, `"/tmp/a b.pdf"`},
		{"Unicode path", "/tmp/報告.pdf", `"/tmp/報告.pdf"`, `"/tmp/報告.pdf"`},
		{"apostrophe only", "/tmp/it's.pdf", `"/tmp/it's.pdf"`, `"/tmp/it's.pdf"`},
		{"dollar", `C:\data\$env.pdf`, `'C:\data\$env.pdf'`, `'C:\data\$env.pdf'`},
		{"backtick", "/tmp/a`b", "'/tmp/a`b'", "'/tmp/a`b'"},
		{"history expansion", "/tmp/a!b", `'/tmp/a!b'`, `'/tmp/a!b'`},
		{"embedded quote", `/tmp/a"b`, `'/tmp/a"b'`, `'/tmp/a"b'`},
		{"apostrophe and dollar", "/tmp/it's $5", `'/tmp/it''s $5'`, `'/tmp/it'\''s $5'`},
		{"typographic quotes", "/tmp/“a” ’b", `'/tmp/“a” ’’b'`, `"/tmp/“a” ’b"`},
		{"terminal escape", "/tmp/a\x1b[31mb", `"/tmp/a\x1b[31mb"`, `"/tmp/a\x1b[31mb"`},
		{"newline", "/tmp/a\nb", `"/tmp/a\nb"`, `"/tmp/a\nb"`},
		{"bidi override", "/tmp/a\u202eb", `"/tmp/a\u202eb"`, `"/tmp/a\u202eb"`},
		{"invalid UTF-8", "/tmp/a\xffb", `"/tmp/a\xffb"`, `"/tmp/a\xffb"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.windows, quotePath(test.path, true))
			assert.Equal(t, test.posix, quotePath(test.path, false))
		})
	}
}
