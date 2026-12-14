// Ported from k8s.io/apimachinery pkg/util/yaml/decoder.go (YAMLReader, LineReader), as
// used by helm.sh/helm/v4@v4.3.2 pkg/chart/v2/loader.LoadValues. Inlined here so that the
// loader does not link apimachinery, which would pull Kubernetes into every binary.
//
// Copyright 2014 The Kubernetes Authors.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package chartmodel

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

const yamlSeparator = "---"

// yamlReader splits a YAML stream into documents, exactly as apimachinery's YAMLReader.
type yamlReader struct {
	reader *lineReader
}

func newYAMLReader(r *bufio.Reader) *yamlReader {
	return &yamlReader{reader: &lineReader{reader: r}}
}

// Read returns a full YAML document.
func (r *yamlReader) Read() ([]byte, error) {
	var buffer bytes.Buffer
	for {
		line, err := r.reader.Read()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		sep := len([]byte(yamlSeparator))
		if i := bytes.Index(line, []byte(yamlSeparator)); i == 0 {
			// We have a potential document terminator
			i += sep
			trimmed := strings.TrimSpace(string(line[i:]))
			// We only allow comments and spaces following the yaml doc separator,
			// otherwise we'll return an error
			if len(trimmed) > 0 && string(trimmed[0]) != "#" {
				return nil, fmt.Errorf("invalid Yaml document separator: %s", trimmed)
			}
			if buffer.Len() != 0 {
				return buffer.Bytes(), nil
			}
			if errors.Is(err, io.EOF) {
				return nil, err
			}
		}
		if errors.Is(err, io.EOF) {
			if buffer.Len() != 0 {
				// If we're at EOF, we have a final, non-terminated line. Return it.
				return buffer.Bytes(), nil
			}
			return nil, err
		}
		buffer.Write(line)
	}
}

type lineReader struct {
	reader *bufio.Reader
}

// Read returns a single line (with '\n' ended) from the underlying reader.
// An error is returned iff there is an error with the underlying reader.
func (r *lineReader) Read() ([]byte, error) {
	var (
		isPrefix = true
		err      error
		line     []byte
		buffer   bytes.Buffer
	)

	for isPrefix && err == nil {
		line, isPrefix, err = r.reader.ReadLine()
		buffer.Write(line)
	}
	buffer.WriteByte('\n')
	return buffer.Bytes(), err
}
