package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func fileValidationCitation(container, file, name string) responseCitation {
	return responseCitation{
		Type: "container_file_citation", ContainerID: container, FileID: file, Filename: name,
	}
}

func fileValidationContent(citations ...responseCitation) responseContent {
	return responseContent{Annotations: citations}
}

func TestResponsesFileCitationCollectRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		cite responseCitation
	}{
		{
			name: "unowned container",
			cite: fileValidationCitation("cont_other", "file_1", "report.txt"),
		},
		{
			name: "invalid filename",
			cite: fileValidationCitation("cont_1", "file_1", "../report.txt"),
		},
		{
			name: "filename too long",
			cite: fileValidationCitation("cont_1", "file_1", strings.Repeat("a", 513)),
		},
		{
			name: "file token path traversal",
			cite: fileValidationCitation("cont_1", "../file_1", "report.txt"),
		},
		{
			name: "file token with dot",
			cite: fileValidationCitation("cont_1", "file_1.name", "report.txt"),
		},
		{
			name: "file token too long",
			cite: fileValidationCitation("cont_1", strings.Repeat("a", 161), "report.txt"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := responseCode{}
			code.remember("cont_1")
			err := code.collect([]responseContent{fileValidationContent(tc.cite)})
			if err == nil || err.Error() != "invalid_container_file" {
				t.Fatalf("collect() error = %v, want invalid_container_file", err)
			}
			if len(code.files) != 0 {
				t.Fatalf("invalid citation retained: %+v", code.files)
			}
		})
	}
}

func TestResponsesFileCitationCollectDedupAndLimit(t *testing.T) {
	code := responseCode{}
	code.remember("cont_1")
	code.remember("cont_2")

	err := code.collect([]responseContent{
		fileValidationContent(
			fileValidationCitation("cont_1", "file_1", "one.txt"),
			fileValidationCitation("cont_1", "file_1", "renamed.txt"),
			fileValidationCitation("cont_2", "file_1", "one.txt"),
		),
		fileValidationContent(
			fileValidationCitation("cont_1", "file_2", "two.txt"),
			fileValidationCitation("cont_1", "file_3", "three.txt"),
			fileValidationCitation("cont_1", "file_4", "four.txt"),
		),
	})
	if err != nil {
		t.Fatalf("collect() error = %v", err)
	}
	if len(code.files) != 5 || code.files[0].Filename != "one.txt" || code.files[1].ContainerID != "cont_2" {
		t.Fatalf("deduplicated files = %+v, want five distinct files retaining first citation", code.files)
	}

	if err := code.collect([]responseContent{fileValidationContent(
		fileValidationCitation("cont_2", "file_1", "again.txt"),
	)}); err != nil || len(code.files) != 5 {
		t.Fatalf("duplicate at limit: error = %v, files = %d", err, len(code.files))
	}

	err = code.collect([]responseContent{fileValidationContent(
		fileValidationCitation("cont_1", "file_5", "five.txt"),
	)})
	if err == nil || err.Error() != "too_many_generated_files" {
		t.Fatalf("sixth file error = %v, want too_many_generated_files", err)
	}
	if len(code.files) != 5 {
		t.Fatalf("sixth file retained: %d files", len(code.files))
	}
}

func fileValidationMetadata(id, container, source string, size int) *http.Response {
	return jsonResponse(fmt.Sprintf(
		`{"id":%q,"object":"container.file","container_id":%q,"source":%q,"bytes":%d}`,
		id, container, source, size,
	))
}

func fileValidationResponse(status int, body string) *http.Response {
	res := jsonResponse(body)
	res.StatusCode = status
	return res
}

type fileValidationBrokenBody struct{}

func (fileValidationBrokenBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func fileValidationPartialResponse(prefix string) *http.Response {
	res := jsonResponse("")
	res.Body = io.NopCloser(io.MultiReader(strings.NewReader(prefix), fileValidationBrokenBody{}))
	return res
}

func newFileValidationTask(t *testing.T, transport transportFunc, files ...responseCitation) (*assistant, *task) {
	t.Helper()
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, transport)
	cfg := configureTest(t, p, func(f *configForm) {
		profile := relayProfile()
		profile.ModelURL = "https://relay.example"
		f.Models = append(f.Models, profile)
		f.Groups = []groupSettings{{ID: "103", Profile: profile.Name, Tools: codeInterpreterToolName}}
	})
	if len(files) == 0 {
		files = []responseCitation{fileValidationCitation("cont_1", "file_1", "report.txt")}
	}
	job := &task{
		config: cfg.forGroup("103"),
		run:    runRecord{Origin: "chat", Group: "103"},
		code:   responseCode{files: files},
	}
	if err := p.checkTask(context.Background(), job); err != nil {
		t.Fatalf("checkTask() rejected response file test task: %v", err)
	}
	return p, job
}

func TestResponsesFileDownloadFailures(t *testing.T) {
	const (
		metadataPath = "/containers/cont_1/files/file_1"
		contentPath  = metadataPath + "/content"
		secondMeta   = "/containers/cont_1/files/file_2"
		secondData   = secondMeta + "/content"
	)

	for _, tc := range []struct {
		name       string
		imageBytes int
		files      []responseCitation
		replies    map[string]*http.Response
		wantPaths  []string
		want       string
	}{
		{
			name: "metadata source user",
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "user", 3),
			},
			wantPaths: []string{metadataPath},
			want:      "invalid_container_file",
		},
		{
			name: "metadata id mismatch",
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_other", "cont_1", "assistant", 3),
			},
			wantPaths: []string{metadataPath},
			want:      "invalid_container_file",
		},
		{
			name:       "quota reduced by generated image bytes",
			imageBytes: generatedMediaBytes - 4,
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "assistant", 5),
				contentPath:  jsonResponse("12345"),
			},
			wantPaths: []string{metadataPath},
			want:      "file_output_too_large",
		},
		{
			name: "content shorter than metadata",
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "assistant", 4),
				contentPath:  jsonResponse("abc"),
			},
			wantPaths: []string{metadataPath, contentPath},
			want:      "invalid_container_file_size",
		},
		{
			name: "content longer than metadata",
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "assistant", 4),
				contentPath:  jsonResponse("abcde"),
			},
			wantPaths: []string{metadataPath, contentPath},
			want:      "invalid_container_file_size",
		},
		{
			name: "abnormal http status",
			replies: map[string]*http.Response{
				metadataPath: fileValidationResponse(http.StatusBadGateway, "upstream"),
			},
			wantPaths: []string{metadataPath},
			want:      "container_download_failed",
		},
		{
			name: "earlier file discarded when later download fails",
			files: []responseCitation{
				fileValidationCitation("cont_1", "file_1", "one.txt"),
				fileValidationCitation("cont_1", "file_2", "two.txt"),
			},
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "assistant", 3),
				contentPath:  jsonResponse("abc"),
				secondMeta:   fileValidationMetadata("file_2", "cont_1", "assistant", 3),
				secondData:   fileValidationResponse(http.StatusServiceUnavailable, "down"),
			},
			wantPaths: []string{metadataPath, contentPath, secondMeta, secondData},
			want:      "container_download_failed",
		},
		{
			name: "partial bytes discarded on content read error",
			replies: map[string]*http.Response{
				metadataPath: fileValidationMetadata("file_1", "cont_1", "assistant", 4),
				contentPath:  fileValidationPartialResponse("ab"),
			},
			wantPaths: []string{metadataPath, contentPath},
			want:      "invalid_container_file_size",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			p, job := newFileValidationTask(t, func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				if res := tc.replies[r.URL.Path]; res != nil {
					return res, nil
				}
				return fileValidationResponse(http.StatusNotFound, ""), nil
			}, tc.files...)
			job.run.Usage.imageBytes = tc.imageBytes

			got, err := p.downloadResponseFiles(context.Background(), job)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("downloadResponseFiles() error = %v, want %s", err, tc.want)
			}
			if len(got) != 0 {
				t.Fatalf("downloadResponseFiles() returned %d partial blocks", len(got))
			}
			if job.run.Usage.Files != 0 {
				t.Fatalf("usage.files = %d after failure", job.run.Usage.Files)
			}
			if !slices.Equal(paths, tc.wantPaths) {
				t.Fatalf("requested paths = %v, want %v", paths, tc.wantPaths)
			}
		})
	}
}
