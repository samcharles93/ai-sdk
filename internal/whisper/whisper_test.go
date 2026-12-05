package whisper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/samcharles93/ai-sdk/chat"
	errx "github.com/samcharles93/ai-sdk/error"
	"github.com/samcharles93/ai-sdk/transcribe"
)

// newTestServer returns an httptest server plus a capture func for the parsed
// multipart form values. The handler writes respBody with the given status.
func newTestServer(t *testing.T, status int, respBody string, capture func(url.Values, *multipart.FileHeader)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			t.Fatalf("parse multipart form: %v", err)
		}
		if r.MultipartForm.File["file"] != nil {
			f := r.MultipartForm.File["file"][0]
			if capture != nil {
				capture(r.PostForm, f)
			}
		} else if capture != nil {
			capture(r.PostForm, nil)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTranscribe_Success(t *testing.T) {
	resp := `{"text":"hello world","language":"en","duration":2.5,"segments":[{"id":0,"seek":0,"start":0.0,"end":1.5,"text":"hello","tokens":[1,2],"temperature":0.0,"avg_logprob":-0.2,"compression_ratio":1.4,"no_speech_prob":0.01}]}`
	srv := newTestServer(t, http.StatusOK, resp, nil)

	out, err := Transcribe(context.Background(), Config{
		Provider:   "openai",
		BaseURL:    srv.URL,
		APIKey:     "k",
		HTTPClient: srv.Client(),
	}, transcribe.TranscribeRequest{
		Model: "whisper-1",
		Audio: []byte("fake audio"),
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if out.Text != "hello world" || out.Language != "en" || out.Duration != 2.5 {
		t.Fatalf("unexpected response: %+v", out)
	}
	if len(out.Segments) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(out.Segments))
	}
	seg := out.Segments[0]
	if seg.ID != 0 || seg.Text != "hello" || seg.Start != 0 || seg.End != 1.5 || seg.Temperature != 0 || seg.AvgLogprob != -0.2 || seg.CompressionRatio != 1.4 || seg.NoSpeechProb != 0.01 {
		t.Fatalf("unexpected segment: %+v", seg)
	}
}

// TestTranscribe_DefaultErrorClassification covers the classification used
// when Config.ClassifyError is nil: only 408, 429 and 5xx are retryable, every
// other status is terminal.
func TestTranscribe_DefaultErrorClassification(t *testing.T) {
	tests := []struct {
		status        int
		want          error
		wantRetryable bool
	}{
		{http.StatusForbidden, transcribe.ErrAuthFailed, false},
		{http.StatusBadRequest, transcribe.ErrInvalidRequest, false},
		{http.StatusRequestEntityTooLarge, transcribe.ErrInvalidRequest, false},
		{http.StatusUnprocessableEntity, transcribe.ErrInvalidRequest, false},
		{http.StatusTooManyRequests, transcribe.ErrRateLimited, true},
		{http.StatusInternalServerError, transcribe.ErrProviderUnavailable, true},
		{http.StatusServiceUnavailable, transcribe.ErrProviderUnavailable, true},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := newTestServer(t, tc.status, `{"error":"boom"}`, nil)

			_, err := Transcribe(context.Background(), Config{
				Provider:   "openai",
				BaseURL:    srv.URL,
				APIKey:     "k",
				HTTPClient: srv.Client(),
			}, transcribe.TranscribeRequest{Model: "whisper-1", Audio: []byte("a")})
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if !strings.HasPrefix(err.Error(), fmt.Sprintf("openai: status %d: ", tc.status)) {
				t.Errorf("unexpected error string: %q", err.Error())
			}
			var perr *errx.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("expected *errx.ProviderError, got %T", err)
			}
			if perr.Retryable != tc.wantRetryable {
				t.Errorf("Retryable = %v, want %v", perr.Retryable, tc.wantRetryable)
			}
		})
	}
}

func TestTranscribe_ClassifyError_Override(t *testing.T) {
	srv := newTestServer(t, http.StatusTooManyRequests, `{"error":"slow down"}`, nil)

	gotCode := 0
	gotSnippet := ""
	cfg := Config{
		Provider:   "groq",
		BaseURL:    srv.URL,
		APIKey:     "k",
		HTTPClient: srv.Client(),
		ClassifyError: func(resp *http.Response, snippet string) error {
			gotCode = resp.StatusCode
			gotSnippet = snippet
			return errors.New("custom")
		},
	}
	_, err := Transcribe(context.Background(), cfg, transcribe.TranscribeRequest{Model: "whisper-1", Audio: []byte("a")})
	if err == nil || err.Error() != "custom" {
		t.Fatalf("expected custom error, got %v", err)
	}
	if gotCode != http.StatusTooManyRequests {
		t.Errorf("classify got code %d, want %d", gotCode, http.StatusTooManyRequests)
	}
	if !strings.Contains(gotSnippet, "slow down") {
		t.Errorf("snippet = %q, want to contain 'slow down'", gotSnippet)
	}
}

// TestTranscribe_FormFields verifies the multipart form is built with the
// expected fields, and that include[] is only written when IncludeFields.
func TestTranscribe_FormFields(t *testing.T) {
	cases := []struct {
		name          string
		includeFields bool
		wantInclude   bool
		wantTS        string
	}{
		{name: "with include", includeFields: true, wantInclude: true, wantTS: "word"},
		{name: "without include", includeFields: false, wantInclude: false, wantTS: "word"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotInclude []string
			var gotTS []string
			var gotModel, gotResponseFormat, gotFileName string

			srv := newTestServer(t, http.StatusOK, `{"text":"ok"}`, func(form url.Values, file *multipart.FileHeader) {
				gotInclude = form["include[]"]
				gotTS = form["timestamp_granularities[]"]
				gotModel = form.Get("model")
				gotResponseFormat = form.Get("response_format")
				if file != nil {
					gotFileName = file.Filename
				}
			})

			po := map[string]any{
				"openai": map[string]any{
					"response_format":         "json",
					"timestamp_granularities": []string{"word"},
					"include":                 []string{"index", "logprob"},
				},
			}
			req := transcribe.TranscribeRequest{
				Model:           "whisper-1",
				Audio:           []byte("fake audio"),
				ProviderOptions: po,
			}

			_, err := Transcribe(context.Background(), Config{
				Provider:      "openai",
				BaseURL:       srv.URL,
				APIKey:        "k",
				HTTPClient:    srv.Client(),
				IncludeFields: tc.includeFields,
			}, req)
			if err != nil {
				t.Fatalf("Transcribe: %v", err)
			}

			if gotModel != "whisper-1" {
				t.Errorf("model = %q, want whisper-1", gotModel)
			}
			if gotResponseFormat != "json" {
				t.Errorf("response_format = %q, want json", gotResponseFormat)
			}
			if len(gotTS) == 0 || gotTS[0] != tc.wantTS {
				t.Errorf("timestamp_granularities[] = %v, want [%s]", gotTS, tc.wantTS)
			}
			if tc.wantInclude {
				if len(gotInclude) != 2 || gotInclude[0] != "index" || gotInclude[1] != "logprob" {
					t.Errorf("include[] = %v, want [index logprob]", gotInclude)
				}
			} else if len(gotInclude) != 0 {
				t.Errorf("include[] = %v, want none", gotInclude)
			}
			if !strings.HasPrefix(gotFileName, "audio.") {
				t.Errorf("file name = %q, want audio.<ext>", gotFileName)
			}
		})
	}
}

// TestTranscribe_RejectsNonJSONResponseFormat verifies a plain text or
// subtitle format is refused rather than failing to decode later.
func TestTranscribe_RejectsNonJSONResponseFormat(t *testing.T) {
	for _, format := range []string{"text", "srt", "vtt"} {
		t.Run(format, func(t *testing.T) {
			srv := newTestServer(t, http.StatusOK, "hello world", nil)

			_, err := Transcribe(context.Background(), Config{
				Provider:   "openai",
				BaseURL:    srv.URL,
				APIKey:     "k",
				HTTPClient: srv.Client(),
			}, transcribe.TranscribeRequest{
				Model:           "whisper-1",
				Audio:           []byte("fake audio"),
				ProviderOptions: map[string]any{"openai": map[string]any{"response_format": format}},
			})
			if !errors.Is(err, transcribe.ErrInvalidRequest) {
				t.Fatalf("expected ErrInvalidRequest, got %v", err)
			}
			if !strings.Contains(err.Error(), format) {
				t.Errorf("error does not name the format: %v", err)
			}
		})
	}
}

func TestTranscribe_MissingModel(t *testing.T) {
	_, err := Transcribe(context.Background(), Config{Provider: "openai"}, transcribe.TranscribeRequest{Audio: []byte("a")})
	if !errors.Is(err, transcribe.ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest, got %v", err)
	}
	if !strings.Contains(err.Error(), "model is required") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestTranscribe_MissingAudio(t *testing.T) {
	_, err := Transcribe(context.Background(), Config{Provider: "openai"}, transcribe.TranscribeRequest{Model: "whisper-1"})
	if !errors.Is(err, transcribe.ErrInvalidRequest) {
		t.Errorf("expected ErrInvalidRequest, got %v", err)
	}
	if !strings.Contains(err.Error(), "audio data is required") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestTranscribe_ContextHeaders covers chat.WithContextHeaders: a caller header
// must reach the multipart transcription request.
func TestTranscribe_ContextHeaders(t *testing.T) {
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		_, _ = io.WriteString(w, `{"text":"hello"}`)
	}))
	defer srv.Close()

	ctx := chat.WithContextHeaders(context.Background(), map[string]string{"X-Trace-Id": "trace-1"})
	_, err := Transcribe(ctx, Config{
		Provider:   "openai",
		BaseURL:    srv.URL,
		APIKey:     "k",
		HTTPClient: srv.Client(),
	}, transcribe.TranscribeRequest{
		Model: "whisper-1",
		Audio: []byte("fake audio"),
	})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if got := gotHeader.Get("X-Trace-Id"); got != "trace-1" {
		t.Errorf("X-Trace-Id: got %q, want trace-1", got)
	}
}
