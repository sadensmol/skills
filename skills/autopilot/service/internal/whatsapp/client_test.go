package whatsapp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sadensmol/autopilot/internal/whatsapp"
)

const token = "wa-access-token-qa" // pragma: allowlist secret

type graphCall struct {
	Method, Path, Auth string
	Body               map[string]any
}

// graph is an httptest Graph API that records each call and answers with status and reply.
type graph struct {
	mu     sync.Mutex
	calls  []graphCall
	status int
	reply  string
}

func (g *graph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	g.mu.Lock()
	g.calls = append(g.calls, graphCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	status, reply := g.status, g.reply
	g.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, reply)
}

func (g *graph) Calls() []graphCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]graphCall(nil), g.calls...)
}

func newGraph(t *testing.T, status int, reply string) (*graph, *whatsapp.Client) {
	t.Helper()
	g := &graph{status: status, reply: reply}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, whatsapp.NewClient(whatsapp.ClientData{GraphURL: srv.URL, PhoneNumberID: "PHONE1", Token: token, HTTP: srv.Client()})
}

// sec-join: the owner's approval must be the exact Graph call, or the owner never gets into the group.
func TestClient_ApproveJoinRequest_PostsTheRequestIDToTheGroup(t *testing.T) {
	g, c := newGraph(t, http.StatusOK, `{"approved_join_requests":["R1"]}`)

	err := c.ApproveJoinRequest(context.Background(), "G1", "R1")

	if err != nil {
		t.Fatalf("ApproveJoinRequest: %v", err)
	}
	calls := g.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v, want one", calls)
	}
	got := calls[0]
	if got.Method != http.MethodPost || got.Path != "/G1/join_requests" || got.Auth != "Bearer "+token {
		t.Errorf("call = %s %s (auth %t), want POST /G1/join_requests with the token", got.Method, got.Path, got.Auth == "Bearer "+token)
	}
	ids, _ := got.Body["join_requests"].([]any)
	if got.Body["messaging_product"] != "whatsapp" || len(ids) != 1 || ids[0] != "R1" {
		t.Errorf("body = %v, want messaging_product whatsapp and join_requests [R1]", got.Body)
	}
}

func TestClient_ApproveJoinRequest_RefusedCallNamesTheRequestAndHidesTheToken(t *testing.T) {
	_, c := newGraph(t, http.StatusBadRequest, `{"error":{"code":131000,"message":"join request not found"}}`)

	err := c.ApproveJoinRequest(context.Background(), "G1", "R1")

	var apiErr *whatsapp.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != 131000 {
		t.Fatalf("err = %v, want the Graph refusal HTTP 400 code 131000", err)
	}
	if !strings.Contains(err.Error(), "R1") || !strings.Contains(err.Error(), "join request not found") {
		t.Errorf("err = %q, want the request id and the Graph message", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Error("the error carries the access token")
	}
}

func TestClient_RefusalWithoutAGraphError_IsTheHTTPStatus(t *testing.T) {
	_, c := newGraph(t, http.StatusBadGateway, `<html>bad gateway</html>`)

	_, err := c.SendText(context.Background(), "G1", "hello")

	var apiErr *whatsapp.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway || apiErr.Message != "Bad Gateway" {
		t.Errorf("err = %v, want an APIError of HTTP 502 Bad Gateway", err)
	}
}

func TestClient_UnreachableAPI_IsAnErrorWithoutTheToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	c := whatsapp.NewClient(whatsapp.ClientData{GraphURL: "http://" + addr, PhoneNumberID: "PHONE1", Token: token})

	_, err = c.SendText(context.Background(), "G1", "hello")

	if err == nil || !strings.Contains(err.Error(), "cannot reach the WhatsApp API") {
		t.Fatalf("err = %v, want cannot reach the WhatsApp API", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Error("the error carries the access token")
	}
}

// metaMedia serves body over TLS for every host, so a Meta media URL reaches it.
func metaMedia(t *testing.T, status int, body []byte) *whatsapp.Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	tls := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tls.ServerName = "example.com"
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		TLSClientConfig: tls,
	}}
	return whatsapp.NewClient(whatsapp.ClientData{GraphURL: srv.URL, PhoneNumberID: "PHONE1", Token: token, HTTP: client})
}

func TestClient_Download_MediaAbove16MBIsRefused(t *testing.T) {
	c := metaMedia(t, http.StatusOK, bytes.Repeat([]byte{1}, 16<<20+1))

	content, err := c.Download(context.Background(), "https://lookaside.fbsbx.com/whatsapp_business/attachments/?mid=1")

	if err == nil || !strings.Contains(err.Error(), "larger than 16 MB") {
		t.Errorf("err = %v (%d bytes), want larger than 16 MB", err, len(content))
	}
}

func TestClient_Download_RefusedMediaIsTheHTTPStatus(t *testing.T) {
	c := metaMedia(t, http.StatusNotFound, []byte(`{"error":{"code":100,"message":"media not found"}}`))

	_, err := c.Download(context.Background(), "https://lookaside.fbsbx.com/whatsapp_business/attachments/?mid=1")

	var apiErr *whatsapp.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Errorf("err = %v, want an APIError of HTTP 404", err)
	}
}

func TestClient_MediaURL_MediaWithoutAURLIsAnError(t *testing.T) {
	_, c := newGraph(t, http.StatusOK, `{"id":"1013859600285441"}`)

	got, err := c.MediaURL(context.Background(), "1013859600285441")

	if err == nil || !strings.Contains(err.Error(), "has no URL") {
		t.Errorf("MediaURL = %q, %v; want the error has no URL", got, err)
	}
}

// Each refused read must be an error: a group made without its id or link would be put in no project file.
func TestClient_RefusedCalls_AreErrorsThatNameTheCall(t *testing.T) {
	_, c := newGraph(t, http.StatusForbidden, `{"error":{"code":10,"message":"permission denied"}}`)
	ctx := context.Background()

	_, groupsErr := c.Groups(ctx)
	_, linkErr := c.InviteLink(ctx, "G1")
	_, uploadErr := c.UploadAudio(ctx, "answer.ogg", []byte("OggS"))

	for want, err := range map[string]error{
		"cannot list the WhatsApp groups":                  groupsErr,
		"cannot read the invite link of WhatsApp group G1": linkErr,
		"cannot upload audio answer.ogg":                   uploadErr,
	} {
		var apiErr *whatsapp.APIError
		if err == nil || !strings.Contains(err.Error(), want) || !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Errorf("err = %v, want %q with the HTTP 403 refusal", err, want)
		}
	}
}

func TestClient_AnswerThatIsNotJSON_IsAnError(t *testing.T) {
	_, c := newGraph(t, http.StatusOK, `not json`)

	groups, err := c.Groups(context.Background())

	if err == nil || !strings.Contains(err.Error(), "cannot read the WhatsApp API answer") {
		t.Errorf("Groups = %v, %v; want cannot read the WhatsApp API answer", groups, err)
	}
}

func TestClient_SendAnsweredWithoutAMessageID_ReturnsNoID(t *testing.T) {
	_, c := newGraph(t, http.StatusOK, `{"messages":[]}`)

	id, err := c.SendText(context.Background(), "G1", "hello")

	if err != nil || id != "" {
		t.Errorf("SendText = %q, %v; want no id and no error", id, err)
	}
}

func TestClient_Download_UnparsableOrUnreachableMediaURL_IsAnError(t *testing.T) {
	_, c := newGraph(t, http.StatusOK, `{}`)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	dialer := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}}}
	unreachable := whatsapp.NewClient(whatsapp.ClientData{GraphURL: "http://" + addr, PhoneNumberID: "PHONE1", HTTP: dialer})

	_, parseErr := c.Download(context.Background(), "https://lookaside.fbsbx.com/%zz")
	_, reachErr := unreachable.Download(context.Background(), "https://lookaside.fbsbx.com/whatsapp_business/attachments/?mid=1")

	if parseErr == nil || !strings.Contains(parseErr.Error(), "is not a Meta media host") {
		t.Errorf("unparsable URL: err = %v, want is not a Meta media host", parseErr)
	}
	if reachErr == nil || !strings.Contains(reachErr.Error(), "cannot download media from lookaside.fbsbx.com") {
		t.Errorf("unreachable host: err = %v, want cannot download media", reachErr)
	}
}
