package external

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test"
)

type cancelHTTPResult struct {
	relation string
	err      error
	data     string
}
type cancelRoundTripper func(*http.Request) (*http.Response, error)

func (f cancelRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func cancelHTTPNode(t *testing.T, endpoint string, stream bool, noBody bool) *RestApiCallNode {
	t.Helper()
	n := (&RestApiCallNode{}).New().(*RestApiCallNode)
	headers := map[string]string{"Content-Type": "application/json"}
	if stream {
		headers["Accept"] = "text/event-stream"
	}
	if err := n.Init(types.NewConfig(), types.Configuration{"restEndpointUrlPattern": endpoint, "requestMethod": "POST", "readTimeoutMs": 0, "headers": headers, "withoutRequestBody": noBody}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.httpClient.CloseIdleConnections() })
	return n
}
func cancelHTTPContext(c context.Context) (types.RuleContext, chan cancelHTTPResult) {
	results := make(chan cancelHTTPResult, 8)
	ctx := test.NewRuleContext(types.NewConfig(), func(msg types.RuleMsg, relation string, err error) {
		results <- cancelHTTPResult{relation, err, msg.GetData()}
	})
	ctx.SetContext(c)
	return ctx, results
}
func cancelHTTPReceive(t *testing.T, results <-chan cancelHTTPResult) cancelHTTPResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(time.Second):
		t.Fatal("HTTP cancel did not finish within 1s")
		return cancelHTTPResult{}
	}
}

func TestRestHTTPContextCancellation(t *testing.T) {
	for _, noBody := range []bool{true, false} {
		t.Run(map[bool]string{true: "no body", false: "body"}[noBody], func(t *testing.T) {
			started := make(chan struct{})
			serverCanceled := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				<-r.Context().Done()
				close(serverCanceled)
			}))
			defer server.Close()
			n := cancelHTTPNode(t, server.URL, false, noBody)
			c, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, results := cancelHTTPContext(c)
			go n.OnMsg(ctx, types.NewMsg(0, "TEST", types.TEXT, nil, "body"))
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("request not started")
			}
			cancel()
			result := cancelHTTPReceive(t, results)
			if result.relation != types.Failure || !errors.Is(result.err, context.Canceled) {
				t.Fatalf("wrong cancel result: %+v", result)
			}
			select {
			case <-serverCanceled:
			case <-time.After(time.Second):
				t.Fatal("server did not observe disconnect")
			}
		})
	}
}

func TestRestHTTPNoLateSuccess(t *testing.T) {
	for _, stream := range []bool{false, true} {
		n := cancelHTTPNode(t, "http://example.invalid", stream, true)
		c, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx, results := cancelHTTPContext(c)
		n.httpClient.Transport = cancelRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.Context() != c {
				t.Error("request lost actual RuleContext")
			}
			cancel()
			return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader("data: late\n")), Header: make(http.Header)}, nil
		})
		n.OnMsg(ctx, types.NewMsg(0, "TEST", types.TEXT, nil, "input"))
		if result := cancelHTTPReceive(t, results); result.relation != types.Failure || !errors.Is(result.err, context.Canceled) {
			t.Fatalf("late success after cancel: %+v", result)
		}
	}
}

type cancelReadBody struct {
	cancel context.CancelFunc
	done   bool
}

func (b *cancelReadBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	b.done = true
	b.cancel()
	return copy(p, "late body"), io.EOF
}
func (*cancelReadBody) Close() error { return nil }
func TestRestHTTPNoLateBodySuccess(t *testing.T) {
	n := cancelHTTPNode(t, "http://example.invalid", false, true)
	c, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, results := cancelHTTPContext(c)
	n.httpClient.Transport = cancelRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: &cancelReadBody{cancel: cancel}, Header: make(http.Header)}, nil
	})
	n.OnMsg(ctx, types.NewMsg(0, "TEST", types.TEXT, nil, "input"))
	if result := cancelHTTPReceive(t, results); result.relation != types.Failure || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("late body success: %+v", result)
	}
}

func TestRestSSECancellationPreservesEvents(t *testing.T) {
	started := make(chan struct{})
	serverCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(serverCanceled)
	}))
	defer server.Close()
	n := cancelHTTPNode(t, server.URL, true, true)
	c, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, results := cancelHTTPContext(c)
	go n.OnMsg(ctx, types.NewMsg(0, "TEST", types.TEXT, nil, "input"))
	<-started
	if result := cancelHTTPReceive(t, results); result.relation != types.Success || result.data != "first" {
		t.Fatalf("normal event lost: %+v", result)
	}
	cancel()
	if result := cancelHTTPReceive(t, results); result.relation != types.Failure || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("SSE did not cancel: %+v", result)
	}
	select {
	case <-serverCanceled:
	case <-time.After(time.Second):
		t.Fatal("SSE peer did not disconnect")
	}
}
