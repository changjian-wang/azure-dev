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
	routes map[string]*zip.File
	urls   map[string]string
	load   chan struct{}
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

func newZIPPreviews(source io.ReaderAt, size int64, response json.RawMessage) (*zipPreviews, error) {
	if size > maxZIPPreviewBytes {
		return nil, errZIPPreviewLimit
	}
	input := &zipIndexReader{ReaderAt: source, remaining: maxZIPIndexBytes}
	archive, err := zip.NewReader(input, size)
	if err != nil {
		return nil, err
	}
	if len(archive.File) > maxZIPEntries {
		return nil, errZIPPreviewLimit
	}
	// Member reads have a separate limit; the index reader is now read-only.
	input.remaining = -1
	entries := make(map[string]*zip.File, len(archive.File))
	for _, file := range archive.File {
		if file.Mode().IsDir() || !fs.ValidPath(file.Name) || file.Name == "." || strings.ContainsAny(file.Name, "\\:") ||
			strings.IndexFunc(file.Name, unicode.IsControl) >= 0 {
			continue
		}
		if _, duplicate := entries[file.Name]; duplicate {
			entries[file.Name] = nil
		} else {
			entries[file.Name] = file
		}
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
	for index, content := range envelope.Result.Contents {
		var servicePath string
		if err := json.Unmarshal(content.Path, &servicePath); err != nil {
			continue
		}
		// analyzeBinary uses input1 for the single input; the rest is an exact ZIP entry name.
		name, ok := strings.CutPrefix(servicePath, "input1/")
		if !ok || previews.urls[servicePath] != "" {
			continue
		}
		file := entries[name]
		if !zipPreviewEligible(file) || hasZIPFileAncestor(name, entries) {
			continue
		}
		prefix := "archive-source/" + strconv.Itoa(index) + "/"
		base := path.Base(name)
		previews.routes[prefix+base] = file
		previews.urls[servicePath] = "./" + prefix + url.PathEscape(base)
	}
	if len(previews.routes) == 0 {
		return nil, nil
	}
	return previews, nil
}

func zipPreviewEligible(file *zip.File) bool {
	if file == nil || !file.Mode().IsRegular() || file.UncompressedSize64 == 0 ||
		file.UncompressedSize64 > maxZIPPreviewBytes || file.Flags&1 != 0 ||
		(file.Method != zip.Store && file.Method != zip.Deflate) {
		return false
	}
	switch strings.ToLower(path.Ext(file.Name)) {
	case ".pdf", ".png", ".jpg", ".jpeg", ".jpe", ".bmp", ".heif", ".heic":
		return true
	default:
		return false
	}
}

func hasZIPFileAncestor(name string, entries map[string]*zip.File) bool {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if _, ok := entries[parent]; ok {
			return true
		}
	}
	return false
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
	stream, err := member.Open()
	if err != nil {
		http.Error(writer, "The ZIP member could not be opened for preview.", http.StatusUnprocessableEntity)
		return
	}
	body, readErr := io.ReadAll(io.LimitReader(zipPreviewReader{Reader: stream, ctx: ctx}, maxZIPPreviewBytes+1))
	err = errors.Join(readErr, stream.Close())
	if ctx.Err() != nil {
		return
	}
	if err != nil || len(body) > maxZIPPreviewBytes || uint64(len(body)) != member.UncompressedSize64 {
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
