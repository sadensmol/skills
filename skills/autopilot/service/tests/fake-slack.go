package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"
)

// SlackChannel is one channel the fake lists.
type SlackChannel struct {
	ID, Name string
	IsMember bool
}

// SlackPost is one chat.postMessage or chat.update call the fake received.
type SlackPost struct {
	Channel, ThreadTS, TS, Text, Blocks string
}

// SlackUpload is one file the fake received through files.getUploadURLExternal, the upload URL and
// files.completeUploadExternal. PostsBefore is the count of chat.postMessage calls before the upload completed.
type SlackUpload struct {
	Channel, ThreadTS, Name, Title string
	Content                        []byte
	PostsBefore                    int
}

// SlackReaction is one reactions.add or reactions.remove call the fake received; Method is add or remove.
type SlackReaction struct {
	Method, Name, Channel, TS string
}

// FakeSlack is an httptest Slack web API; it never opens a socket.
type FakeSlack struct {
	Server *httptest.Server

	// Channels is what conversations.list returns, two per page.
	Channels []SlackChannel
	// Messages are what conversations.history returns, by channel|ts.
	Messages map[string]string
	// History and Threads are the JSON messages of a channel, and of a thread by channel|ts, for a read with no latest.
	History map[string][]string
	Threads map[string][]string
	// RejectHistory makes conversations.history answer ok:false with this error code.
	RejectHistory string
	// RejectWith makes every chat call answer ok:false with this error code.
	RejectWith string
	// RejectUploads makes files.getUploadURLExternal answer ok:false with this error code, as a missing scope does.
	RejectUploads string
	// RejectCards makes chat.postMessage answer ok:false when the message carries blocks, as a card does.
	RejectCards bool

	mu        sync.Mutex
	posts     []SlackPost
	updates   []SlackPost
	reactions []SlackReaction
	uploads   []SlackUpload
	// pending are the files between files.getUploadURLExternal and files.completeUploadExternal, by file id.
	pending map[string]*SlackUpload
	// reacted holds the reactions on the messages, as channel|ts|name, so a repeat answers like slack does.
	reacted map[string]bool
	counter int
	// files are the attached files by name, served at /files/<name>.
	files map[string][]byte
	// replies are raw JSON thread replies by channel|thread ts|ts, for a read of one reply.
	replies map[string]string
}

func NewFakeSlack(t *testing.T) *FakeSlack {
	f := &FakeSlack{reacted: map[string]bool{}, files: map[string][]byte{}, pending: map[string]*SlackUpload{}, replies: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// API returns a Slack client that talks to the fake.
func (f *FakeSlack) API() *slack.Client {
	return slack.New("fake-token", slack.OptionAPIURL(f.Server.URL+"/api/"))
}

func (f *FakeSlack) Posts() []SlackPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SlackPost(nil), f.posts...)
}

func (f *FakeSlack) Updates() []SlackPost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SlackPost(nil), f.updates...)
}

func (f *FakeSlack) Uploads() []SlackUpload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SlackUpload(nil), f.uploads...)
}

func (f *FakeSlack) Reactions() []SlackReaction {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]SlackReaction(nil), f.reactions...)
}

// AddFile makes a file downloadable and returns its private download link.
func (f *FakeSlack) AddFile(name string, content []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = content
	return f.Server.URL + "/files/" + name
}

// AddReply makes one raw JSON message readable as the reply ts in the thread of a channel.
func (f *FakeSlack) AddReply(channel, threadTS, ts, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[fmt.Sprintf("%s|%s|%s", channel, threadTS, ts)] = message
}

func (f *FakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name, ok := strings.CutPrefix(r.URL.Path, "/files/"); ok {
		content, found := f.files[name]
		if !found {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if _, err := w.Write(content); err != nil {
			return
		}
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/upload/"); ok {
		f.receiveUpload(w, r, id)
		return
	}
	_ = r.ParseForm()
	w.Header().Set("Content-Type", "application/json")
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	if f.RejectWith != "" && strings.HasPrefix(method, "chat.") {
		fmt.Fprintf(w, `{"ok":false,"error":%q}`, f.RejectWith)
		return
	}
	if f.RejectCards && method == "chat.postMessage" && r.PostForm.Get("blocks") != "" {
		fmt.Fprint(w, `{"ok":false,"error":"internal_error"}`)
		return
	}
	switch method {
	case "chat.postMessage":
		f.counter++
		ts := fmt.Sprintf("1700000000.%06d", f.counter)
		f.posts = append(f.posts, postFrom(r.PostForm, ts))
		fmt.Fprintf(w, `{"ok":true,"channel":%q,"ts":%q}`, r.PostForm.Get("channel"), ts)
	case "chat.update":
		f.updates = append(f.updates, postFrom(r.PostForm, r.PostForm.Get("ts")))
		fmt.Fprintf(w, `{"ok":true,"channel":%q,"ts":%q}`, r.PostForm.Get("channel"), r.PostForm.Get("ts"))
	case "chat.getPermalink":
		ts := r.Form.Get("message_ts")
		fmt.Fprintf(w, `{"ok":true,"channel":%q,"permalink":%q}`, r.Form.Get("channel"),
			"https://slack.example/archives/"+r.Form.Get("channel")+"/p"+strings.ReplaceAll(ts, ".", ""))
	case "conversations.history":
		if f.RejectHistory != "" {
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, f.RejectHistory)
			return
		}
		if r.Form.Get("latest") == "" {
			fmt.Fprintf(w, `{"ok":true,"messages":[%s]}`, strings.Join(f.History[r.Form.Get("channel")], ","))
			return
		}
		key := r.Form.Get("channel") + "|" + r.Form.Get("latest")
		text, found := f.Messages[key]
		if !found {
			fmt.Fprint(w, `{"ok":true,"messages":[]}`)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"messages":[{"type":"message","user":"UOWNER","text":%q,"ts":%q}]}`, text, r.Form.Get("latest"))
	case "conversations.replies":
		if r.Form.Get("latest") == "" {
			fmt.Fprintf(w, `{"ok":true,"messages":[%s]}`, strings.Join(f.Threads[r.Form.Get("channel")+"|"+r.Form.Get("ts")], ","))
			return
		}
		if reply, found := f.replies[r.Form.Get("channel")+"|"+r.Form.Get("ts")+"|"+r.Form.Get("latest")]; found {
			fmt.Fprintf(w, `{"ok":true,"messages":[%s]}`, reply)
			return
		}
		for _, post := range f.posts {
			if post.Channel != r.Form.Get("channel") || post.ThreadTS != r.Form.Get("ts") || post.TS != r.Form.Get("latest") { continue }
			for _, update := range f.updates {
				if update.Channel == post.Channel && update.TS == post.TS { post.Text, post.Blocks = update.Text, update.Blocks }
			}
			blocks := post.Blocks
			if blocks == "" { blocks = "[]" }
			fmt.Fprintf(w, `{"ok":true,"messages":[{"type":"message","user":"UBOT","text":%q,"ts":%q,"blocks":%s}]}`, post.Text, post.TS, blocks)
			return
		}
		text, found := f.Messages[r.Form.Get("channel")+"|"+r.Form.Get("latest")]
		if !found || r.Form.Get("ts") == "" {
			fmt.Fprint(w, `{"ok":true,"messages":[]}`)
			return
		}
		// slack answers with the first message of the thread too
		fmt.Fprintf(w, `{"ok":true,"messages":[{"type":"message","user":"UOWNER","text":"first","ts":%q},{"type":"message","user":"UOWNER","text":%q,"ts":%q}]}`,
			r.Form.Get("ts"), text, r.Form.Get("latest"))
	case "conversations.list":
		f.writeChannels(w, r.PostForm.Get("cursor"))
	case "reactions.add", "reactions.remove":
		f.react(w, strings.TrimPrefix(method, "reactions."), r.PostForm)
	case "files.getUploadURLExternal":
		f.uploadURL(w, r.PostForm)
	case "files.completeUploadExternal":
		f.completeUpload(w, r.PostForm)
	default:
		fmt.Fprintf(w, `{"ok":false,"error":"unknown_method"}`)
	}
}

// react records the call and answers already_reacted or no_reaction where slack does.
func (f *FakeSlack) react(w http.ResponseWriter, method string, form url.Values) {
	rec := SlackReaction{Method: method, Name: form.Get("name"), Channel: form.Get("channel"), TS: form.Get("timestamp")}
	f.reactions = append(f.reactions, rec)
	key := fmt.Sprintf("%s|%s|%s", rec.Channel, rec.TS, rec.Name)
	switch {
	case method == "add" && f.reacted[key]:
		fmt.Fprint(w, `{"ok":false,"error":"already_reacted"}`)
	case method == "remove" && !f.reacted[key]:
		fmt.Fprint(w, `{"ok":false,"error":"no_reaction"}`)
	default:
		f.reacted[key] = method == "add"
		fmt.Fprint(w, `{"ok":true}`)
	}
}

// uploadURL starts an upload: it answers a file id and an upload URL on the fake's own host, which slack-go
// accepts as a URL that may receive the token.
func (f *FakeSlack) uploadURL(w http.ResponseWriter, form url.Values) {
	if f.RejectUploads != "" {
		fmt.Fprintf(w, `{"ok":false,"error":%q}`, f.RejectUploads)
		return
	}
	f.counter++
	id := fmt.Sprintf("F%06d", f.counter)
	f.pending[id] = &SlackUpload{Name: form.Get("filename")}
	fmt.Fprintf(w, `{"ok":true,"file_id":%q,"upload_url":%q}`, id, f.Server.URL+"/upload/"+id)
}

// receiveUpload keeps the content of the multipart file field of a started upload.
func (f *FakeSlack) receiveUpload(w http.ResponseWriter, r *http.Request, id string) {
	up, ok := f.pending[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()
	content, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	up.Content = content
	fmt.Fprint(w, "OK")
}

// completeUpload shares the uploaded files into the channel and thread of the call and records them.
func (f *FakeSlack) completeUpload(w http.ResponseWriter, form url.Values) {
	var files []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(form.Get("files")), &files); err != nil || len(files) == 0 {
		fmt.Fprint(w, `{"ok":false,"error":"invalid_arguments"}`)
		return
	}
	type summary struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	out := struct {
		OK    bool      `json:"ok"`
		Files []summary `json:"files"`
	}{OK: true}
	for _, file := range files {
		up, ok := f.pending[file.ID]
		if !ok || up.Content == nil {
			fmt.Fprint(w, `{"ok":false,"error":"file_not_found"}`)
			return
		}
		delete(f.pending, file.ID)
		up.Channel = form.Get("channel_id")
		up.ThreadTS = form.Get("thread_ts")
		up.Title = file.Title
		up.PostsBefore = len(f.posts)
		f.uploads = append(f.uploads, *up)
		out.Files = append(out.Files, summary{ID: file.ID, Title: file.Title})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *FakeSlack) writeChannels(w http.ResponseWriter, cursor string) {
	const page = 2
	start := 0
	if cursor != "" {
		_, _ = fmt.Sscanf(cursor, "c%d", &start)
	}
	end := min(start+page, len(f.Channels))
	type ch struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		IsMember bool   `json:"is_member"`
	}
	out := struct {
		OK       bool `json:"ok"`
		Channels []ch `json:"channels"`
		Meta     struct {
			Next string `json:"next_cursor"`
		} `json:"response_metadata"`
	}{OK: true, Channels: []ch{}}
	for _, c := range f.Channels[start:end] {
		out.Channels = append(out.Channels, ch{ID: c.ID, Name: c.Name, IsMember: c.IsMember})
	}
	if end < len(f.Channels) {
		out.Meta.Next = fmt.Sprintf("c%d", end)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func postFrom(form url.Values, ts string) SlackPost {
	return SlackPost{
		Channel:  form.Get("channel"),
		ThreadTS: form.Get("thread_ts"),
		TS:       ts,
		Text:     form.Get("text"),
		Blocks:   form.Get("blocks"),
	}
}

// FakeSocket stands in for the Socket Mode client: it feeds events and records acks.
type FakeSocket struct {
	Events chan socketmode.Event

	mu   sync.Mutex
	acks []string
	runs int
	done chan struct{}
}

func NewFakeSocket() *FakeSocket {
	return &FakeSocket{Events: make(chan socketmode.Event, 16), done: make(chan struct{})}
}

// RunContext blocks like the real client until the context ends or Drop is called.
func (f *FakeSocket) RunContext(ctx context.Context) error {
	f.mu.Lock()
	f.runs++
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		return fmt.Errorf("fake connection dropped")
	}
}

// Drop ends RunContext with an error.
func (f *FakeSocket) Drop() {
	close(f.done)
}

func (f *FakeSocket) AckCtx(_ context.Context, envelopeID string, _ any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, envelopeID)
	return nil
}

// Runs is how many times the connection was dialed.
func (f *FakeSocket) Runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

func (f *FakeSocket) Acks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.acks...)
}
