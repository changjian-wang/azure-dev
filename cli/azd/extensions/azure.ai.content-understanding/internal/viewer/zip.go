// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxZIPPreviewBytes = 64 << 20
	maxZIPIndexBytes   = 4 << 20
	maxZIPEntries      = 4096
)

var errZIPPreviewLimit = errors.New("ZIP exceeds the Viewer preview limits")

type zipPreviews struct {
	routes            map[string]*zip.File
	urls              map[string]string
	load              chan struct{}
	nestedUnavailable bool
}

type zipIndexReader struct {
	io.ReaderAt
	remaining int
}

func (r *zipIndexReader) ReadAt(buf []byte, offset int64) (int, error) {
	if r.remaining < 0 {
		return r.ReaderAt.ReadAt(buf, offset)
	}
	if len(buf) > r.remaining {
		return 0, errZIPPreviewLimit
	}
	count, err := r.ReaderAt.ReadAt(buf, offset)
	r.remaining -= count
	return count, err
}

func indexZIP(source io.ReaderAt, size int64, entriesLeft *int) (map[string]*zip.File, error) {
	if size > maxZIPPreviewBytes {
		return nil, errZIPPreviewLimit
	}
	input := &zipIndexReader{ReaderAt: source, remaining: maxZIPIndexBytes}
	archive, err := zip.NewReader(input, size)
	if err != nil {
		return nil, err
	}
	if len(archive.File) > *entriesLeft {
		return nil, errZIPPreviewLimit
	}
	*entriesLeft -= len(archive.File)
	// Member reads have a separate limit; the index reader is now read-only.
	input.remaining = -1
	entries := make(map[string]*zip.File, len(archive.File))
	for _, file := range archive.File {
		if file.Mode().IsDir() || !validZIPName(file.Name) {
			continue
		}
		if _, duplicate := entries[file.Name]; duplicate {
			entries[file.Name] = nil
		} else {
			entries[file.Name] = file
		}
	}
	return entries, nil
}

func validZIPName(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:") &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

func newZIPPreviews(ctx context.Context, source io.ReaderAt, size int64, response json.RawMessage) (*zipPreviews, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	outerEntriesLeft := maxZIPEntries
	entries, err := indexZIP(source, size, &outerEntriesLeft)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Result struct {
			Contents []struct {
				Path json.RawMessage `json:"path"`
			} `json:"contents"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return nil, err
	}
	previews := &zipPreviews{routes: map[string]*zip.File{}, urls: map[string]string{}, load: make(chan struct{}, 1)}
	nested := make(map[string]map[string]*zip.File)
	nestedBytesLeft, nestedEntriesLeft := uint64(maxZIPPreviewBytes), maxZIPEntries
	for index, content := range envelope.Result.Contents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var servicePath string
		if err := json.Unmarshal(content.Path, &servicePath); err != nil {
			continue
		}
		// analyzeBinary uses input1 for the single input; the rest is an exact ZIP entry name.
		name, ok := strings.CutPrefix(servicePath, "input1/")
		if !ok || !validZIPName(name) || previews.urls[servicePath] != "" {
			continue
		}
		file, direct := entries[name]
		if parent := zipFileAncestor(name, entries); parent != "" {
			if direct || !strings.EqualFold(path.Ext(parent), ".zip") || !strings.EqualFold(path.Ext(name), ".pdf") ||
				zipFileAncestor(parent, entries) != "" {
				continue
			}
			members, indexed := nested[parent]
			if !indexed {
				members, err = indexNestedZIP(ctx, entries[parent], &nestedBytesLeft, &nestedEntriesLeft)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					previews.nestedUnavailable = true
				}
				nested[parent] = members
			}
			child := name[len(parent)+1:]
			if zipFileAncestor(child, members) != "" {
				continue
			}
			file = members[child]
		}
		if !zipPreviewEligible(file) {
			continue
		}
		prefix := "archive-source/" + strconv.Itoa(index) + "/"
		base := path.Base(name)
		previews.routes[prefix+base] = file
		previews.urls[servicePath] = "./" + prefix + url.PathEscape(base)
	}
	if len(previews.routes) == 0 && !previews.nestedUnavailable {
		return nil, nil
	}
	return previews, nil
}

func indexNestedZIP(
	ctx context.Context, file *zip.File, bytesLeft *uint64, entriesLeft *int,
) (map[string]*zip.File, error) {
	if !zipMemberReadable(file) || file.UncompressedSize64 > *bytesLeft || *entriesLeft == 0 {
		return nil, errZIPPreviewLimit
	}
	// Bound decompression across all referenced containers, including failed attempts.
	*bytesLeft -= file.UncompressedSize64
	body, err := readZIPMember(ctx, file)
	if err != nil {
		return nil, err
	}
	return indexZIP(bytes.NewReader(body), int64(len(body)), entriesLeft)
}

func zipMemberReadable(file *zip.File) bool {
	return file != nil && file.Mode().IsRegular() && file.UncompressedSize64 > 0 &&
		file.UncompressedSize64 <= maxZIPPreviewBytes && file.Flags&1 == 0 &&
		(file.Method == zip.Store || file.Method == zip.Deflate)
}

func zipPreviewEligible(file *zip.File) bool {
	if !zipMemberReadable(file) {
		return false
	}
	switch strings.ToLower(path.Ext(file.Name)) {
	case ".pdf", ".png", ".jpg", ".jpeg", ".jpe", ".bmp", ".heif", ".heic":
		return true
	default:
		return false
	}
}

func zipFileAncestor(name string, entries map[string]*zip.File) string {
	for end := strings.LastIndexByte(name, '/'); end >= 0; end = strings.LastIndexByte(name[:end], '/') {
		if _, ok := entries[name[:end]]; ok {
			return name[:end]
		}
	}
	return ""
}

type zipPreviewReader struct {
	io.Reader
	ctx context.Context
}

func (r zipPreviewReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func readZIPMember(ctx context.Context, member *zip.File) ([]byte, error) {
	stream, err := member.Open()
	if err != nil {
		return nil, err
	}
	size := int64(member.UncompressedSize64)
	body, readErr := io.ReadAll(io.LimitReader(zipPreviewReader{Reader: stream, ctx: ctx}, size+1))
	if err := errors.Join(readErr, stream.Close()); err != nil {
		return nil, err
	}
	if int64(len(body)) != size {
		return nil, errZIPPreviewLimit
	}
	return body, nil
}

func (s *Session) serveZIPPreview(writer http.ResponseWriter, request *http.Request, member *zip.File) {
	ctx := request.Context()
	select {
	case s.zip.load <- struct{}{}:
		defer func() { <-s.zip.load }()
	case <-ctx.Done():
		return
	}
	if !s.sourceUnchanged() {
		http.Error(writer, "The viewer source is no longer available or has changed.", http.StatusGone)
		return
	}
	body, err := readZIPMember(ctx, member)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		http.Error(writer, "The ZIP member could not be read within the preview limits.", http.StatusUnprocessableEntity)
		return
	}
	if !s.sourceUnchanged() {
		http.Error(writer, "The viewer source is no longer available or has changed.", http.StatusGone)
		return
	}
	reader := bytes.NewReader(body)
	contentType, err := sourceContentType(ctx, reader, int64(len(body)))
	if err != nil {
		http.Error(writer, "The ZIP member does not have a supported source preview.", http.StatusUnsupportedMediaType)
		return
	}
	writer.Header().Set("Content-Type", contentType)
	http.ServeContent(writer, request, path.Base(member.Name), time.Time{}, reader)
}
