package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/sadensmol/autopilot/internal/domain"
)

// WhatsAppSend is one call of /<phone id>/messages; Accepted is false when the fake refused it.
type WhatsAppSend struct {
	MessagingProduct, RecipientType, To, Type string
	Text, MediaID                             string
	Template, Language, TemplateText          string
	Accepted                                  bool
}

// WhatsAppUpload is one file the fake received at /<phone id>/media.
type WhatsAppUpload struct {
	ID, MessagingProduct, Type, FileName string
	Content                              []byte
}

// WhatsAppGroupCreate is one call of POST /<phone id>/groups.
type WhatsAppGroupCreate struct {
	MessagingProduct, Subject, JoinApprovalMode string
}

// WhatsAppRequest is one HTTP request the fake received, by host and path without the API version.
type WhatsAppRequest struct {
	Method, Host, Path, Query string
}

type fakeMedia struct {
	content []byte
	url     string
	missing bool
}

type plannedGroup struct {
	group      domain.WhatsAppGroup
	invite     string
	afterLists int
	created    bool
}

// FakeWhatsApp is an httptest TLS fake of the WhatsApp Business Cloud API: messages, media, groups and invite links.
// Its HTTP client sends every host to it, so the real Graph and media hosts work unchanged.
type FakeWhatsApp struct {
	Server        *httptest.Server
	Token         string
	PhoneNumberID string

	mu             sync.Mutex
	sends          []WhatsAppSend
	uploads        []WhatsAppUpload
	creates        []WhatsAppGroupCreate
	requests       []WhatsAppRequest
	listCalls      int
	groups         []domain.WhatsAppGroup
	invites        map[string]string
	planned        []*plannedGroup
	media          map[string]fakeMedia
	failSendStatus int
	failSendCode   int
	failFreeForm   int
	failCreate     string
	counter        int
}

var graphVersion = regexp.MustCompile(`^/v\d+\.\d+`)

// waMediaHost is the Meta host that serves the media files.
const waMediaHost = "lookaside.fbsbx.com"

func NewFakeWhatsApp(t *testing.T, token, phoneNumberID string) *FakeWhatsApp {
	f := &FakeWhatsApp{Token: token, PhoneNumberID: phoneNumberID, invites: map[string]string{}, media: map[string]fakeMedia{}}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// HTTP is a client that dials the fake for every host and trusts its certificate under the name example.com.
func (f *FakeWhatsApp) HTTP() *http.Client {
	addr := f.Server.Listener.Addr().String()
	tls := f.Server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tls.ServerName = "example.com"
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
		TLSClientConfig: tls,
	}}
}

func (f *FakeWhatsApp) Sends() []WhatsAppSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WhatsAppSend(nil), f.sends...)
}

// Accepted are the sends the fake took, to a group.
func (f *FakeWhatsApp) Accepted(groupID string) []WhatsAppSend {
	var out []WhatsAppSend
	for _, s := range f.Sends() {
		if s.Accepted && s.To == groupID {
			out = append(out, s)
		}
	}
	return out
}

// Texts are the bodies of the accepted text sends to a group.
func (f *FakeWhatsApp) Texts(groupID string) []string {
	var out []string
	for _, s := range f.Accepted(groupID) {
		if s.Type == "text" {
			out = append(out, s.Text)
		}
	}
	return out
}

func (f *FakeWhatsApp) Uploads() []WhatsAppUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WhatsAppUpload(nil), f.uploads...)
}

func (f *FakeWhatsApp) Creates() []WhatsAppGroupCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WhatsAppGroupCreate(nil), f.creates...)
}

func (f *FakeWhatsApp) Requests() []WhatsAppRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]WhatsAppRequest(nil), f.requests...)
}

// ListCalls counts the reads of the group list.
func (f *FakeWhatsApp) ListCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

// FailSends refuses every send with this HTTP status and Graph error code.
func (f *FakeWhatsApp) FailSends(status, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSendStatus, f.failSendCode = status, code
}

// RefuseFreeForm refuses every send that is not a template with this Graph error code, as a closed window does.
func (f *FakeWhatsApp) RefuseFreeForm(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failFreeForm = code
}

// FailCreate refuses the group creation with this error message.
func (f *FakeWhatsApp) FailCreate(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCreate = message
}

// AddGroup lists a group that exists already.
func (f *FakeWhatsApp) AddGroup(id, subject, invite string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groups = append(f.groups, domain.WhatsAppGroup{ID: id, Subject: subject})
	f.invites[id] = invite
}

// OnCreate makes a creation with this subject list a new group after afterLists more reads of the list.
func (f *FakeWhatsApp) OnCreate(subject, id, invite string, afterLists int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.planned = append(f.planned, &plannedGroup{group: domain.WhatsAppGroup{ID: id, Subject: subject}, invite: invite, afterLists: afterLists})
}

// AddMedia serves a media file by its id on the Meta media host.
func (f *FakeWhatsApp) AddMedia(id string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.media[id] = fakeMedia{content: content, url: fmt.Sprintf("https://%s/whatsapp_business/attachments/?mid=%s", waMediaHost, id)}
}

// MediaAt makes the media id resolve to url, and serves the content at its path too.
func (f *FakeWhatsApp) MediaAt(id, url string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.media[id] = fakeMedia{content: content, url: url}
}

// MissingMedia makes the media id unknown, as an expired media id is.
func (f *FakeWhatsApp) MissingMedia(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.media[id] = fakeMedia{missing: true}
}

func (f *FakeWhatsApp) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := graphVersion.ReplaceAllString(r.URL.Path, "")
	f.requests = append(f.requests, WhatsAppRequest{Method: r.Method, Host: r.Host, Path: path, Query: r.URL.RawQuery})
	w.Header().Set("Content-Type", "application/json")
	if r.Header.Get("Authorization") != fmt.Sprintf("Bearer %s", f.Token) {
		graphError(w, http.StatusUnauthorized, 190, "Invalid OAuth access token")
		return
	}
	phone := fmt.Sprintf("/%s/", f.PhoneNumberID)
	switch {
	case r.Method == http.MethodPost && path == phone+"messages":
		f.send(w, r)
	case r.Method == http.MethodPost && path == phone+"media":
		f.upload(w, r)
	case r.Method == http.MethodPost && path == phone+"groups":
		f.create(w, r)
	case r.Method == http.MethodGet && path == phone+"groups":
		f.list(w)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/invite_link"):
		f.invite(w, strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/invite_link"))
	case r.Method == http.MethodGet:
		f.serveMedia(w, r, path)
	default:
		graphError(w, http.StatusNotFound, 100, "Unsupported request")
	}
}

func graphError(w http.ResponseWriter, status, code int, message string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"message":%q,"type":"OAuthException","code":%d,"fbtrace_id":"AbCdEf"}}`, message, code)
}

func (f *FakeWhatsApp) send(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessagingProduct string `json:"messaging_product"`
		RecipientType    string `json:"recipient_type"`
		To               string `json:"to"`
		Type             string `json:"type"`
		Text             struct {
			Body string `json:"body"`
		} `json:"text"`
		Audio struct {
			ID string `json:"id"`
		} `json:"audio"`
		Template struct {
			Name     string `json:"name"`
			Language struct {
				Code string `json:"code"`
			} `json:"language"`
			Components []struct {
				Type       string `json:"type"`
				Parameters []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"parameters"`
			} `json:"components"`
		} `json:"template"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		graphError(w, http.StatusBadRequest, 100, "Invalid JSON")
		return
	}
	sent := WhatsAppSend{MessagingProduct: body.MessagingProduct, RecipientType: body.RecipientType, To: body.To, Type: body.Type,
		Text: body.Text.Body, MediaID: body.Audio.ID, Template: body.Template.Name, Language: body.Template.Language.Code}
	for _, c := range body.Template.Components {
		for _, p := range c.Parameters {
			sent.TemplateText += p.Text
		}
	}
	switch {
	case f.failSendStatus != 0:
		f.sends = append(f.sends, sent)
		graphError(w, f.failSendStatus, f.failSendCode, "Service temporarily unavailable")
		return
	case f.failFreeForm != 0 && body.Type != "template":
		f.sends = append(f.sends, sent)
		graphError(w, http.StatusBadRequest, f.failFreeForm, "Re-engagement message")
		return
	}
	sent.Accepted = true
	f.sends = append(f.sends, sent)
	f.counter++
	fmt.Fprintf(w, `{"messaging_product":"whatsapp","messages":[{"id":"wamid.out.%d"}]}`, f.counter)
}

func (f *FakeWhatsApp) upload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		graphError(w, http.StatusBadRequest, 100, "Invalid upload")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		graphError(w, http.StatusBadRequest, 100, "The file is missing")
		return
	}
	defer file.Close()
	content, err := io.ReadAll(file)
	if err != nil {
		graphError(w, http.StatusBadRequest, 100, "Unreadable file")
		return
	}
	f.counter++
	id := fmt.Sprintf("media-up-%d", f.counter)
	f.uploads = append(f.uploads, WhatsAppUpload{ID: id, MessagingProduct: r.FormValue("messaging_product"), Type: r.FormValue("type"),
		FileName: header.Filename, Content: content})
	fmt.Fprintf(w, `{"id":%q}`, id)
}

func (f *FakeWhatsApp) create(w http.ResponseWriter, r *http.Request) {
	var raw struct {
		MessagingProduct string `json:"messaging_product"`
		Subject          string `json:"subject"`
		JoinApprovalMode string `json:"join_approval_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		graphError(w, http.StatusBadRequest, 100, "Invalid JSON")
		return
	}
	body := WhatsAppGroupCreate{MessagingProduct: raw.MessagingProduct, Subject: raw.Subject, JoinApprovalMode: raw.JoinApprovalMode}
	f.creates = append(f.creates, body)
	if f.failCreate != "" {
		graphError(w, http.StatusBadRequest, 131000, f.failCreate)
		return
	}
	for _, p := range f.planned {
		if p.group.Subject == body.Subject {
			p.created = true
		}
	}
	fmt.Fprint(w, `{"messaging_product":"whatsapp","request_id":"req-1"}`)
}

func (f *FakeWhatsApp) list(w http.ResponseWriter) {
	f.listCalls++
	groups := append([]domain.WhatsAppGroup(nil), f.groups...)
	for _, p := range f.planned {
		if !p.created {
			continue
		}
		if p.afterLists > 0 {
			p.afterLists--
			continue
		}
		groups = append(groups, p.group)
		f.invites[p.group.ID] = p.invite
	}
	items := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		items = append(items, map[string]any{"id": g.ID, "subject": g.Subject, "created_at": 1797724800})
	}
	raw, err := json.Marshal(map[string]any{"data": map[string]any{"groups": items},
		"paging": map[string]any{"cursors": map[string]any{"after": "", "before": ""}}})
	if err != nil {
		graphError(w, http.StatusInternalServerError, 1, "cannot encode")
		return
	}
	_, _ = w.Write(raw)
}

func (f *FakeWhatsApp) invite(w http.ResponseWriter, groupID string) {
	link, ok := f.invites[groupID]
	if !ok {
		graphError(w, http.StatusNotFound, 100, "Unknown group")
		return
	}
	fmt.Fprintf(w, `{"messaging_product":"whatsapp","invite_link":%q}`, link)
}

func (f *FakeWhatsApp) serveMedia(w http.ResponseWriter, r *http.Request, path string) {
	if mid := r.URL.Query().Get("mid"); strings.HasPrefix(path, "/whatsapp_business/attachments") && mid != "" {
		m, ok := f.media[mid]
		if !ok || m.missing {
			graphError(w, http.StatusNotFound, 100, "Unknown media")
			return
		}
		w.Header().Set("Content-Type", "audio/ogg")
		_, _ = w.Write(m.content)
		return
	}
	for _, m := range f.media {
		if m.url != "" && !m.missing && strings.HasSuffix(m.url, path) && path != "/" {
			w.Header().Set("Content-Type", "audio/ogg")
			_, _ = w.Write(m.content)
			return
		}
	}
	id := strings.TrimPrefix(path, "/")
	m, ok := f.media[id]
	if !ok || m.missing {
		graphError(w, http.StatusNotFound, 100, "Unknown media")
		return
	}
	fmt.Fprintf(w, `{"messaging_product":"whatsapp","url":%q,"mime_type":"audio/ogg","sha256":"abc","file_size":"%d","id":%q}`,
		m.url, len(m.content), id)
}
