package requestplugin

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/requestpatch"
)

// formSpan locates a part's payload in the original stored body.
type formSpan struct {
	start, end int64
	// An empty payload may share the header's final line break with the
	// following boundary. Inserting text then needs its own separator.
	separator string
}

func readDiskForm(boundary string, storage common.BodyStorage) (*formBody, []byte, error) {
	reader, err := storage.NewReader()
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()
	form := &formBody{boundary: boundary, storage: storage}
	view, err := form.read(reader)
	if err != nil {
		return nil, nil, err
	}
	form.spans, err = form.diskLayout()
	if err != nil || len(form.spans) != form.parts {
		return nil, nil, errFormLayout
	}
	return form, view, nil
}

// diskLayout scans boundary and header lines in bounded chunks, including
// files with no line breaks. Offsets let rewrites retain every untouched byte.
func (f *formBody) diskLayout() ([]formSpan, error) {
	source, err := f.storage.NewReader()
	if err != nil {
		return nil, err
	}
	defer source.Close()
	reader := bufio.NewReader(source)
	delimiter := []byte("--" + f.boundary)
	var spans []formSpan
	var offset int64
	var previous byte
	newline := 0
	lineEnding := []byte("\r\n")
	lineStart, headers := true, false
	for {
		line, err := reader.ReadSlice('\n')
		if lineStart {
			final := false
			rest, boundary := bytes.CutPrefix(line, delimiter)
			if boundary {
				rest, final = bytes.CutPrefix(rest, []byte("--"))
				rest = bytes.TrimLeft(rest, " \t")
				if len(spans) == 0 && !final && bytes.Equal(rest, []byte("\n")) {
					lineEnding = []byte("\n")
				}
				boundary = bytes.Equal(rest, lineEnding) || final && len(rest) == 0
				// A bare LF inside a CRLF file is payload, not a boundary.
				if len(spans) > 0 && spans[len(spans)-1].start != offset && newline < len(lineEnding) {
					boundary = false
				}
			}
			if boundary {
				if len(spans) > 0 {
					span := &spans[len(spans)-1]
					span.end = offset - int64(len(lineEnding))
					if span.start == offset {
						span.end = offset
						span.separator = string(lineEnding)
					}
					if span.start < 0 || span.end < span.start {
						return nil, errFormLayout
					}
				}
				if final {
					return spans, nil
				}
				spans = append(spans, formSpan{start: -1})
				headers = true
			} else if headers && (bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n"))) {
				spans[len(spans)-1].start = offset + int64(len(line))
				headers = false
			}
		}
		offset += int64(len(line))
		lineStart = !errors.Is(err, bufio.ErrBufferFull)
		if len(line) > 0 {
			newline = 0
			if line[len(line)-1] == '\n' {
				newline = 1
				if len(line) > 1 && line[len(line)-2] == '\r' || len(line) == 1 && previous == '\r' {
					newline = 2
				}
			}
			previous = line[len(line)-1]
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				return nil, errFormLayout
			}
			return nil, err
		}
	}
}

// rebuildStored replaces only changed text payloads and spools the result
// directly to disk. Headers, binary parts, preamble and epilogue stay intact.
func (f *formBody) rebuildStored(view []byte) (common.BodyStorage, error) {
	source, err := f.storage.NewReader()
	if err != nil {
		return nil, err
	}
	defer source.Close()
	reader, ok := source.(io.ReaderAt)
	if !ok {
		return nil, errors.New("disk form storage must support random access")
	}
	values := f.replacements(view)
	var readers []io.Reader
	var offset int64
	for index, span := range f.spans {
		value, changed := values[index]
		if !changed {
			continue
		}
		readers = append(readers, io.NewSectionReader(reader, offset, span.start-offset), strings.NewReader(value))
		if span.separator != "" {
			readers = append(readers, strings.NewReader(span.separator))
		}
		offset = span.end
	}
	readers = append(readers, io.NewSectionReader(reader, offset, f.storage.Size()-offset))
	return common.CreateDiskBodyStorageFromReader(io.MultiReader(readers...), requestpatch.MaxBodyBytes())
}
