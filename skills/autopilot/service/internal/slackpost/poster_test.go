package slackpost_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"

	"github.com/sadensmol/autopilot/internal/slackpost"
	"github.com/sadensmol/autopilot/tests"
)

func TestEscape(t *testing.T) {
	require.Equal(t, "a &amp; b &lt;c&gt;", slackpost.Escape("a & b <c>"))
}

func TestThread_EscapesText(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	require.NoError(t, p.Thread(t.Context(), "C1", "1.1", "a <!channel> & <b>"))

	posts := fake.Posts()
	require.Len(t, posts, 1)
	require.Equal(t, "C1", posts[0].Channel)
	require.Equal(t, "1.1", posts[0].ThreadTS)
	require.Equal(t, "a &lt;!channel&gt; &amp; &lt;b&gt;", posts[0].Text)
}

func TestCard_EscapesAndLinks(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	ts, err := p.Card(t.Context(), "C1", "1.1", slackpost.Card{
		IssueKey: "ACME-1", Title: "Fix <b> & more", URL: "https://linear.example/acme/ACME-1?a=1&b=2|x y",
	})

	require.NoError(t, err)
	posts := fake.Posts()
	require.Len(t, posts, 1)
	require.Equal(t, ts, posts[0].TS)
	require.Equal(t, "1.1", posts[0].ThreadTS)
	text := sectionText(t, posts[0].Blocks)
	require.Equal(t, "*<https://linear.example/acme/ACME-1?a=1&amp;b=2%7Cx%20y|ACME-1>* Fix &lt;b&gt; &amp; more", text)
	require.Contains(t, posts[0].Blocks, `"action_id":"cancel-run"`)
	require.Contains(t, posts[0].Blocks, `"confirm":{`, "one wrong tap must not cancel a run")
	require.Contains(t, posts[0].Blocks, `"value":"ACME-1"`)
}

func TestCard_NoLinkForNonHTTP(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	_, err := p.Card(t.Context(), "C1", "", slackpost.Card{IssueKey: "ACME-1", Title: "t", URL: "javascript:alert(1)"})

	require.NoError(t, err)
	require.NotContains(t, fake.Posts()[0].Blocks, "javascript")
	require.NotContains(t, fake.Posts()[0].Blocks, "<javascript")
}

func TestUpdateCard_DropsCancelButton(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	err := p.UpdateCard(t.Context(), "C1", "9.9", slackpost.Card{
		IssueKey: "ACME-1", Title: "t", URL: "https://linear.example/ACME-1", State: "Canceled <by owner>",
	})

	require.NoError(t, err)
	ups := fake.Updates()
	require.Len(t, ups, 1)
	require.Equal(t, "9.9", ups[0].TS)
	require.NotContains(t, ups[0].Blocks, "cancel-run")
	require.Equal(t, "*<https://linear.example/ACME-1|ACME-1>* t\n_Canceled &lt;by owner&gt;_", sectionText(t, ups[0].Blocks))
}

func TestNotPosted(t *testing.T) {
	require.True(t, slackpost.NotPosted(slack.SlackErrorResponse{Err: "channel_not_found"}))
	require.True(t, slackpost.NotPosted(&slack.RateLimitedError{}))
	require.False(t, slackpost.NotPosted(errors.New("connection reset")))
	require.Equal(t, "not_in_channel", slackpost.ErrorCode(slack.SlackErrorResponse{Err: "not_in_channel"}))
	require.Empty(t, slackpost.ErrorCode(errors.New("x")))
}

func TestPost_RejectionMapsToNotPosted(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	fake.RejectWith = "channel_not_found"
	p := slackpost.NewPoster(fake.API())

	err := p.Thread(t.Context(), "C1", "", "hi")

	require.Error(t, err)
	require.True(t, slackpost.NotPosted(err))
	require.Equal(t, "channel_not_found", slackpost.ErrorCode(err))
}

func TestChannels_PagesAndMembership(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	fake.Channels = []tests.SlackChannel{{ID: "C1", Name: "general"}, {ID: "C2", Name: "acme-app", IsMember: true}, {ID: "C3", Name: "acme-web", IsMember: true}}
	p := slackpost.NewPoster(fake.API())

	got, err := p.Channels(t.Context())

	require.NoError(t, err)
	require.Equal(t, []slackpost.Channel{
		{ID: "C1", Name: "general"},
		{ID: "C2", Name: "acme-app", IsMember: true},
		{ID: "C3", Name: "acme-web", IsMember: true},
	}, got)
}

// sectionText decodes the posted blocks json and returns the text of the first section.
func sectionText(t *testing.T, raw string) string {
	t.Helper()
	var blocks []struct {
		Type string `json:"type"`
		Text struct {
			Text string `json:"text"`
		} `json:"text"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &blocks))
	require.NotEmpty(t, blocks)
	require.Equal(t, "section", blocks[0].Type)
	return blocks[0].Text.Text
}

func TestPermalink(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	link, err := p.Permalink(t.Context(), "C1", "1700000100.000100")

	require.NoError(t, err)
	require.Equal(t, "https://slack.example/archives/C1/p1700000100000100", link)
}

func TestReact_AlreadyReactedIsNoError(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())
	require.NoError(t, p.React(t.Context(), "C1", "1.1", slackpost.ReactionWorking))

	err := p.React(t.Context(), "C1", "1.1", slackpost.ReactionWorking)

	require.NoError(t, err)
	require.Equal(t, []tests.SlackReaction{
		{Method: "add", Name: "hourglass_flowing_sand", Channel: "C1", TS: "1.1"},
		{Method: "add", Name: "hourglass_flowing_sand", Channel: "C1", TS: "1.1"},
	}, fake.Reactions())
}

func TestUnreact_NoReactionIsNoError(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	err := p.Unreact(t.Context(), "C1", "1.1", slackpost.ReactionWorking)

	require.NoError(t, err)
	require.Equal(t, []tests.SlackReaction{{Method: "remove", Name: "hourglass_flowing_sand", Channel: "C1", TS: "1.1"}}, fake.Reactions())
}

func TestPRCard_HasReviewLinkAndMergeButton(t *testing.T) {
	fake := tests.NewFakeSlack(t)
	p := slackpost.NewPoster(fake.API())

	_, err := p.PRCard(t.Context(), "C1", "1.1", slackpost.PRCard{
		IssueKey: "ACM-7", PRURL: "https://github.com/o/r/pull/7", UserID: "U1", Text: "✅ PR open <x>",
	})

	require.NoError(t, err)
	posts := fake.Posts()
	require.Len(t, posts, 1)
	require.Equal(t, "1.1", posts[0].ThreadTS)
	require.Equal(t, "<@U1> ✅ PR open &lt;x&gt;", posts[0].Text)
	require.Equal(t, "<@U1> ✅ PR open &lt;x&gt;", sectionText(t, posts[0].Blocks))
	require.Contains(t, posts[0].Blocks, `"url":"https://github.com/o/r/pull/7/files"`)
	require.Contains(t, posts[0].Blocks, `"action_id":"merge-pr"`)
	require.Contains(t, posts[0].Blocks, `"value":"ACM-7 https://github.com/o/r/pull/7"`)
}

func limitedPRPoster(t *testing.T) (*slackpost.Poster, *tests.FakeSlack, *slack.Client) {
	t.Helper()
	fake := tests.NewFakeSlack(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("invalid Slack form: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/api/chat.update" && utf8.RuneCountInString(r.PostForm.Get("text")) > 4000 {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":false,"error":"msg_too_long"}`)
			return
		}
		var blocks []struct {
			Type string `json:"type"`
			Text struct {
				Text string `json:"text"`
			} `json:"text"`
			Elements []json.RawMessage `json:"elements"`
		}
		if err := json.Unmarshal([]byte(r.PostForm.Get("blocks")), &blocks); err != nil {
			t.Errorf("invalid Slack blocks: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		invalid := len(blocks) > 50
		for _, block := range blocks {
			if block.Type == "section" && (utf8.RuneCountInString(block.Text.Text) > 3000 || block.Text.Text == "") {
				invalid = true
			}
			if block.Type == "context" {
				for _, raw := range block.Elements {
					var element struct {
						Text string `json:"text"`
					}
					if err := json.Unmarshal(raw, &element); err != nil {
						t.Errorf("invalid Slack context: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if utf8.RuneCountInString(element.Text) > 3000 {
						invalid = true
					}
				}
			}
		}
		if invalid {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"ok":false,"error":"invalid_blocks"}`)
			return
		}
		fake.Server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	api := slack.New("fake-token", slack.OptionAPIURL(fmt.Sprintf("%s/api/", server.URL)))
	return slackpost.NewPoster(api), fake, api
}

func requirePRText(t *testing.T, post tests.SlackPost, card slackpost.PRCard) {
	t.Helper()
	var blocks []struct {
		Type string `json:"type"`
		Text struct {
			Text string `json:"text"`
		} `json:"text"`
	}
	require.NoError(t, json.Unmarshal([]byte(post.Blocks), &blocks))
	require.LessOrEqual(t, len(blocks), 50)
	var escaped, rendered strings.Builder
	for _, block := range blocks {
		if block.Type != "section" {
			continue
		}
		require.LessOrEqual(t, utf8.RuneCountInString(block.Text.Text), 3000)
		escaped.WriteString(block.Text.Text)
		rendered.WriteString(html.UnescapeString(block.Text.Text))
	}
	expected := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(card.Text)
	original := card.Text
	if card.UserID != "" {
		expected = fmt.Sprintf("<@%s> %s", card.UserID, expected)
		original = fmt.Sprintf("<@%s> %s", card.UserID, original)
	}
	require.Equal(t, expected, escaped.String(), "every escaped acceptance character must survive in order")
	require.Equal(t, original, rendered.String(), "section boundaries must not split escaped entities")
	if utf8.RuneCountInString(expected) <= 4000 {
		require.Equal(t, expected, post.Text)
	} else {
		require.LessOrEqual(t, utf8.RuneCountInString(post.Text), 4000)
		require.Contains(t, post.Text, "Full acceptance checklist in the message blocks.")
	}
}

func TestPRCard_CompleteManualCasesFitSlackSections(t *testing.T) {
	t.Parallel()
	p, fake, api := limitedPRPoster(t)
	const prURL = "https://github.example/acme/docs-site/pull/123"
	var manual strings.Builder
	fmt.Fprintf(&manual, "✅ PR ready: %s\nCheck by hand before you merge:", prURL)
	for criterion := 1; criterion <= 11; criterion++ {
		text := fmt.Sprintf("\n• AC%d: Review the acme docs-site reference page at https://docs.example/guide/%d. happy: Follow the links and confirm the heading, table, and keyboard controls. negative: Reject missing sections or a mismatched destination. edge: Keep Unicode labels 🧭 Ω 界, literal <section> & examples, and adjacent punctuation unchanged. %s",
			criterion, criterion, strings.Repeat("Repeat this neutral checklist item for every sample page and verify the expected placeholder labels. ", 16))
		length := 950
		if criterion == 11 {
			length = 10578 - utf8.RuneCountInString(manual.String())
		}
		require.GreaterOrEqual(t, utf8.RuneCountInString(text), length)
		manual.WriteString(string([]rune(text)[:length]))
	}
	card := slackpost.PRCard{IssueKey: "ABC-123", Repo: "docs-site", UserID: "U1", PRURL: prURL,
		TestURL: "https://test.example/test/ABC-123/docs-site", Text: manual.String()}
	t.Logf("synthetic manual PR text: %d characters, %d criteria", utf8.RuneCountInString(card.Text), strings.Count(card.Text, "\n• AC"))
	require.Equal(t, 10578, utf8.RuneCountInString(card.Text))
	require.Equal(t, 11, strings.Count(card.Text, "\n• AC"))
	unsplit := fmt.Sprintf("<@U1> %s", strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(card.Text))
	_, _, err := api.PostMessageContext(t.Context(), "C1", slack.MsgOptionText(unsplit, false),
		slack.MsgOptionBlocks(slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, unsplit, false, false), nil, nil)))
	require.Equal(t, "invalid_blocks", slackpost.ErrorCode(err))
	require.Empty(t, fake.Posts())

	ts, err := p.PRCard(t.Context(), "C1", "1.1", card)

	require.NoError(t, err)
	require.Len(t, fake.Posts(), 1)
	post := fake.Posts()[0]
	require.Equal(t, ts, post.TS)
	require.Equal(t, "1.1", post.ThreadTS)
	requirePRText(t, post, card)
	var blocks []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(post.Blocks), &blocks))
	require.Len(t, blocks, 5)
	require.Contains(t, post.Blocks, `"action_id":"review-pr"`)
	require.Contains(t, post.Blocks, `"url":"https://github.example/acme/docs-site/pull/123/files"`)
	require.Contains(t, post.Blocks, `"action_id":"merge-pr"`)
	require.Contains(t, post.Blocks, `"action_id":"test-pr"`)
	require.Contains(t, post.Blocks, `"value":"ABC-123 https://github.example/acme/docs-site/pull/123"`)

	card.TestApp = "https://preview.example/docs-site"
	require.NoError(t, p.UpdatePRCard(t.Context(), "C1", ts, card))
	require.Len(t, fake.Updates(), 1)
	update := fake.Updates()[0]
	require.Equal(t, ts, update.TS)
	requirePRText(t, update, card)
	require.Contains(t, update.Blocks, `"action_id":"open-test-app"`)
	require.Contains(t, update.Blocks, `"url":"https://preview.example/docs-site"`)
	require.Contains(t, update.Blocks, `"action_id":"stop-test"`)
	require.Contains(t, update.Blocks, `"value":"ABC-123 docs-site"`)
	require.NotContains(t, update.Blocks, `"action_id":"test-pr"`)

	card.State = "Closed without a merge."
	require.NoError(t, p.UpdatePRCard(t.Context(), "C1", ts, card))
	require.Len(t, fake.Updates(), 2)
	closed := fake.Updates()[1]
	require.Equal(t, ts, closed.TS)
	requirePRText(t, closed, card)
	require.Contains(t, closed.Blocks, `"text":"Closed without a merge."`)
	require.NotContains(t, closed.Blocks, `"type":"actions"`)
}

func TestPRCard_UnicodeAndEscapingSurviveSectionBoundaries(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"exact section": strings.Repeat("a", 2994),
		"one character over": strings.Repeat("a", 2995),
		"entity across boundary": fmt.Sprintf("%s<&>", strings.Repeat("a", 2993)),
		"exact fallback": strings.Repeat("界", 3994),
		"fallback one character over": strings.Repeat("界", 3995),
		"entity expansion crosses fallback": strings.Repeat("&", 800),
		"unicode without newlines": strings.Repeat("👩‍💻界<&>", 1000),
		"maximum message": strings.Repeat("界", 39994),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, fake, _ := limitedPRPoster(t)
			card := slackpost.PRCard{IssueKey: "ACM-7", PRURL: "https://github.com/o/r/pull/7", UserID: "U1", Text: text}
			ts, err := p.PRCard(t.Context(), "C1", "1.1", card)
			require.NoError(t, err)
			require.Len(t, fake.Posts(), 1)
			requirePRText(t, fake.Posts()[0], card)
			if name == "exact section" {
				var blocks []json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(fake.Posts()[0].Blocks), &blocks))
				require.Len(t, blocks, 2)
			}
			card.State = "Merged."
			require.NoError(t, p.UpdatePRCard(t.Context(), "C1", ts, card))
			require.Len(t, fake.Updates(), 1)
			requirePRText(t, fake.Updates()[0], card)
			require.Contains(t, fake.Updates()[0].Blocks, `"text":"Merged."`)
			require.NotContains(t, fake.Updates()[0].Blocks, `"type":"actions"`)
		})
	}
}

func TestPRCard_OverflowFailsBeforePostingOrRedrawing(t *testing.T) {
	t.Parallel()
	for name, card := range map[string]slackpost.PRCard{
		"message overflow": {Text: strings.Repeat("x", 40001)},
		"escaping expands past message limit": {Text: strings.Repeat("&", 8001)},
		"more than fifty sections": {Text: strings.Repeat("x", 3000*50)},
		"state overflow": {Text: "The acceptance text stays.", State: strings.Repeat("界", 3001)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, fake, _ := limitedPRPoster(t)
			card.IssueKey = "ACM-7"
			card.PRURL = "https://github.com/o/r/pull/7"
			ts, err := p.PRCard(t.Context(), "C1", "1.1", card)
			require.ErrorContains(t, err, "exceeds")
			require.Empty(t, ts)
			require.Empty(t, fake.Posts())
			require.ErrorContains(t, p.UpdatePRCard(t.Context(), "C1", "9.9", card), "exceeds")
			require.Empty(t, fake.Updates())
		})
	}
}

func TestCloseCard_RebuildsSlackNormalizedSectionsWithoutLosingText(t *testing.T) {
	t.Parallel()
	for _, returnedMetadata := range []bool{false, true} {
		t.Run(fmt.Sprintf("returned metadata %t", returnedMetadata), func(t *testing.T) {
			t.Parallel()
			const url = "https://docs.example/acceptance"
			const ts = "1700000000.000002"
			var mu sync.Mutex
			var saved []map[string]any
			var normalized string
			updates := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch r.URL.Path {
				case "/api/chat.postMessage":
					if err := json.Unmarshal([]byte(r.Form.Get("blocks")), &saved); err != nil {
						t.Error(err)
						return
					}
					text := saved[0]["text"].(map[string]any)
					normalized = strings.ReplaceAll(text["text"].(string), url, fmt.Sprintf("<%s>", url))
					text["text"] = normalized
					if returnedMetadata {
						text["emoji"] = false
					}
					fmt.Fprintf(w, `{"ok":true,"channel":"C1","ts":%q}`, ts)
				case "/api/conversations.replies":
					blocks, err := json.Marshal(saved)
					if err != nil {
						t.Error(err)
						return
					}
					fmt.Fprintf(w, `{"ok":true,"messages":[{"ts":%q,"text":"PR acceptance checklist","blocks":%s}]}`, ts, blocks)
				case "/api/chat.update":
					var blocks []map[string]any
					if err := json.Unmarshal([]byte(r.Form.Get("blocks")), &blocks); err != nil {
						t.Error(err)
						return
					}
					for _, block := range blocks {
						if text, ok := block["text"].(map[string]any); ok {
							_, emoji := text["emoji"]
							if len(utf16.Encode([]rune(text["text"].(string)))) > 3000 || (text["type"] == "mrkdwn" && emoji) {
								fmt.Fprint(w, `{"ok":false,"error":"invalid_blocks","response_metadata":{"messages":["[ERROR] invalid text [json-pointer:/blocks/0/text/text]"]}}`)
								return
							}
						}
					}
					updates++
					saved = blocks
					fmt.Fprintf(w, `{"ok":true,"channel":"C1","ts":%q}`, ts)
				default:
					t.Errorf("unexpected native card call: %s", r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)
			p := slackpost.NewPoster(slack.New("fake-token", slack.OptionAPIURL(fmt.Sprintf("%s/api/", server.URL))))
			repetitions := 90
			if returnedMetadata {
				repetitions = 2
			}
			card := slackpost.PRCard{IssueKey: "ABC-123", PRURL: "https://github.com/acme/reference/pull/1",
				Text: fmt.Sprintf("%sΩ & <section> 👩‍💻", strings.Repeat(fmt.Sprintf("%s ", url), repetitions))}
			posted, err := p.PRCard(t.Context(), "C1", "1700000000.000001", card)
			require.NoError(t, err)
			require.Equal(t, ts, posted)
			if !returnedMetadata {
				require.Greater(t, utf8.RuneCountInString(normalized), 3000)
			}

			err = p.CloseCard(t.Context(), slackpost.CardLocation{ChannelID: "C1", ThreadTS: "1700000000.000001", TS: ts}, "Merged.")

			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, 1, updates)
			var retained strings.Builder
			for _, block := range saved {
				require.NotEqual(t, "actions", block["type"])
				if block["type"] == "section" {
					text := block["text"].(map[string]any)
					retained.WriteString(text["text"].(string))
					require.True(t, text["verbatim"].(bool))
				}
			}
			require.Equal(t, normalized, retained.String())
		})
	}
}

func TestCloseCard_ConfirmsStateThatSlackReturnsEscaped(t *testing.T) {
	// fails when a closed card whose state holds a mention is retried forever because Slack escapes < and > on readback
	t.Parallel()
	const ts = "1700000000.000003"
	const state = "Approved by <@U123> for abc1234"
	var mu sync.Mutex
	saved := []map[string]any{
		{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "Review ready"}},
		{"type": "actions", "elements": []map[string]any{{"type": "button", "action_id": "approve", "text": map[string]any{"type": "plain_text", "text": "Approve"}}}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/api/conversations.replies":
			blocks, err := json.Marshal(saved)
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"messages":[{"ts":%q,"text":"Review ready","blocks":%s}]}`, ts, blocks)
		case "/api/chat.update":
			var blocks []map[string]any
			if err := json.Unmarshal([]byte(r.Form.Get("blocks")), &blocks); err != nil {
				t.Error(err)
				return
			}
			escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
			for _, block := range blocks {
				elements, _ := block["elements"].([]any)
				for _, element := range elements {
					if text, ok := element.(map[string]any); ok && text["type"] == "plain_text" {
						text["text"] = escape.Replace(text["text"].(string))
					}
				}
			}
			saved = blocks
			fmt.Fprintf(w, `{"ok":true,"channel":"C1","ts":%q}`, ts)
		default:
			t.Errorf("unexpected native card call: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	p := slackpost.NewPoster(slack.New("fake-token", slack.OptionAPIURL(fmt.Sprintf("%s/api/", server.URL))))

	err := p.CloseCard(t.Context(), slackpost.CardLocation{ChannelID: "C1", ThreadTS: "1700000000.000001", TS: ts}, state)

	require.NoError(t, err)
}


func TestCloseCard_ConfirmsAmpersandStateThatSlackReturnsEscaped(t *testing.T) {
	// fails when a closed state with & or > is never confirmed because Slack returns it as &amp; and &gt;
	t.Parallel()
	const channel = "C1"
	const thread = "1700000000.000001"
	const ts = "1700000000.000004"
	const state = "Merged & live -> prod by <@U7>"
	fake := tests.NewFakeSlack(t)
	fake.AddReply(channel, thread, ts, fmt.Sprintf(`{"type":"message","user":"UBOT","ts":%q,"text":"Review ready","blocks":[`+
		`{"type":"section","text":{"type":"mrkdwn","text":"Review ready"}},`+
		`{"type":"context","block_id":"card-closed","elements":[{"type":"plain_text","text":%q}]}]}`,
		ts, "Merged &amp; live -&gt; prod by &lt;@U7&gt;"))
	p := slackpost.NewPoster(fake.API())

	err := p.CloseCard(t.Context(), slackpost.CardLocation{ChannelID: channel, ThreadTS: thread, TS: ts}, state)

	require.NoError(t, err)
	require.Len(t, fake.Updates(), 1)
}

func TestCloseCard_RetainsReturnedFieldsAndContextWithSafeValidationDiagnostics(t *testing.T) {
	t.Parallel()
	const privateText = "synthetic-private-card-marker"
	const state = "Merged."
	const ts = "1700000000.000002"
	field := strings.Repeat("界", 2001)
	text := fmt.Sprintf("%s &amp; &lt;section&gt; <https://docs.example/check|check>", privateText)
	contextText := "Keep every manual edge case."
	saved := []map[string]any{
		{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text, "emoji": false},
			"fields": []any{map[string]any{"type": "plain_text", "text": field, "emoji": true, "verbatim": true}}},
		{"type": "context", "elements": []any{map[string]any{"type": "mrkdwn", "text": contextText, "emoji": false}}},
		{"type": "actions", "elements": []any{map[string]any{"type": "button", "action_id": "merge-pr", "text": map[string]any{"type": "plain_text", "text": "Merge"}}}},
	}
	var mu sync.Mutex
	reject := true
	accepted := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/api/conversations.replies":
			blocks, err := json.Marshal(saved)
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"ok":true,"messages":[{"ts":%q,"text":"Acceptance checklist","blocks":%s}]}`, ts, blocks)
		case "/api/chat.update":
			if reject {
				fmt.Fprintf(w, `{"ok":false,"error":"invalid_blocks","response_metadata":{"messages":[%q]}}`, fmt.Sprintf("invalid value %s [json-pointer:/blocks/0/text/text]", privateText))
				return
			}
			var blocks []map[string]any
			if err := json.Unmarshal([]byte(r.Form.Get("blocks")), &blocks); err != nil {
				t.Error(err)
				return
			}
			for _, block := range blocks {
				if raw, ok := block["text"].(map[string]any); ok {
					_, emoji := raw["emoji"]
					_, verbatim := raw["verbatim"]
					if len(utf16.Encode([]rune(raw["text"].(string)))) > 3000 ||
						(raw["type"] == "mrkdwn" && emoji) || (raw["type"] == "plain_text" && verbatim) {
						fmt.Fprint(w, `{"ok":false,"error":"invalid_blocks"}`)
						return
					}
				}
				if fields, ok := block["fields"].([]any); ok {
					for _, value := range fields {
						if utf8.RuneCountInString(value.(map[string]any)["text"].(string)) > 2000 {
							fmt.Fprint(w, `{"ok":false,"error":"invalid_blocks"}`)
							return
						}
					}
				}
			}
			accepted++
			saved = blocks
			fmt.Fprintf(w, `{"ok":true,"channel":"C1","ts":%q}`, ts)
		default:
			t.Errorf("unexpected card call: %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	p := slackpost.NewPoster(slack.New("fake-token", slack.OptionAPIURL(fmt.Sprintf("%s/api/", server.URL))))
	location := slackpost.CardLocation{ChannelID: "C1", ThreadTS: "1700000000.000001", TS: ts}
	diagnostic, err := p.CardSummary(t.Context(), location)
	require.NoError(t, err)
	require.Contains(t, diagnostic, `"runes":2001`)
	require.NotContains(t, diagnostic, privateText)
	require.NotContains(t, diagnostic, "https://docs.example")
	err = p.CloseCard(t.Context(), location, state)
	require.Equal(t, "invalid_blocks", slackpost.ErrorCode(err))
	require.Contains(t, err.Error(), `validation_paths=["/blocks/0/text/text"]`)
	require.NotContains(t, err.Error(), privateText)
	mu.Lock()
	reject = false
	mu.Unlock()
	require.NoError(t, p.CloseCard(t.Context(), location, state))
	mu.Lock()
	var retained strings.Builder
	for _, block := range saved {
		require.NotEqual(t, "actions", block["type"])
		if block["type"] == "section" {
			retained.WriteString(block["text"].(map[string]any)["text"].(string))
		}
	}
	require.Equal(t, fmt.Sprintf("%s%s%s", text, field, contextText), retained.String())
	require.Equal(t, 1, accepted)
	saved = []map[string]any{{"type": "future_card_block", "text": privateText}}
	mu.Unlock()
	err = p.CloseCard(t.Context(), location, state)
	require.ErrorContains(t, err, "unsupported retained block")
	require.NotContains(t, err.Error(), privateText)
	mu.Lock()
	require.Equal(t, 1, accepted, "unknown content must not be silently dropped by an update")
	mu.Unlock()
}
