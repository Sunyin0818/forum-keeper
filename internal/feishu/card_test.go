package feishu

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/libra"
	"github.com/Sunyin0818/forum-keeper/internal/v2ex"
)

// Realistic `text` values: V2EX sends an HTML fragment here, not a plain phrase.
const (
	replyText   = `<a href="/member/alice" target="_blank"><strong>alice</strong></a> 在 <a href="/t/555#reply28" class="topic-link">关于 xxx 的讨论</a> 里回复了你`
	mentionText = `<a href="/member/bob" target="_blank"><strong>bob</strong></a> 在 <a href="/t/555#reply9" class="topic-link">关于 xxx 的讨论</a> 里提到了你`
	thanksText  = `<a href="/member/carol" target="_blank"><strong>carol</strong></a> 在 <a href="/t/555#reply3" class="topic-link">关于 xxx 的讨论</a> 感谢了你的主题`
)

func TestKindOf(t *testing.T) {
	cases := map[string]string{
		"回复了你的主题":        KindReply,
		"在回复中提到了你":       KindMention,
		"感谢了你的主题":        KindThanks,
		"关注了你":           KindOther,
		"something else": KindOther,
		// The real payloads are HTML fragments.
		replyText:   KindReply,
		mentionText: KindMention,
		thanksText:  KindThanks,
	}
	for text, want := range cases {
		if got := KindOf(text); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestTopicTitleFromText(t *testing.T) {
	for _, text := range []string{replyText, mentionText, thanksText} {
		if got := TopicTitleFromText(text); got != "关于 xxx 的讨论" {
			t.Errorf("TopicTitleFromText = %q, want %q", got, "关于 xxx 的讨论")
		}
	}
	// No topic anchor (e.g. a thanks without one) must yield "", so the caller
	// falls back to the API instead of rendering an empty line.
	if got := TopicTitleFromText("<strong>x</strong> 感谢了你的主题"); got != "" {
		t.Fatalf("expected empty title, got %q", got)
	}
}

func TestActionLabelNeverLeaksHTML(t *testing.T) {
	for _, text := range []string{replyText, mentionText, thanksText, "<b>weird</b> thing", ""} {
		got := actionLabel(v2ex.Notification{Text: text})
		if strings.ContainsAny(got, "<>") {
			t.Errorf("actionLabel(%q) leaked markup: %q", text, got)
		}
	}
}

func TestBuildCardWithRealisticTextHasNoHTML(t *testing.T) {
	items := []v2ex.Notification{{
		ID:              1,
		Text:            replyText,
		Payload:         "/t/555#reply28",
		PayloadRendered: `@<a href="/member/Sunyin">Sunyin</a> 我也遇到过同样的问题`,
		Member:          v2ex.Member{Username: "alice"},
	}}

	// No titles map: the title must come out of the notification's own text.
	card := BuildCard(items, nil)
	if card.Header.Title.Content != "💬 V2EX · 回复了你" {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}

	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(b)
	for _, bad := range []string{"<a ", "</a>", "<strong>", "class=", "target="} {
		if strings.Contains(body, bad) {
			t.Fatalf("card leaked %q:\n%s", bad, body)
		}
	}
	if !strings.Contains(body, "关于 xxx 的讨论") {
		t.Fatalf("topic title was not extracted from text:\n%s", body)
	}
	if !strings.Contains(body, "@alice") {
		t.Fatalf("member missing:\n%s", body)
	}
}

func TestTopicIDAndSnippet(t *testing.T) {
	it := v2ex.Notification{
		Payload:         "/t/123456#reply7",
		PayloadRendered: `<a href="/member/alice">@alice</a> 我也遇到了同样的问题 &amp; 已经解决了`,
	}
	if got := TopicID(it); got != 123456 {
		t.Fatalf("TopicID = %d, want 123456", got)
	}
	got := Snippet(it)
	if !strings.Contains(got, "@alice") || !strings.Contains(got, "& 已经解决了") {
		t.Fatalf("Snippet = %q", got)
	}
	if strings.Contains(got, "<a") {
		t.Fatalf("Snippet still contains HTML: %q", got)
	}
}

func TestSnippetPrefersPlainPayload(t *testing.T) {
	it := v2ex.Notification{
		Payload:         "@Sunyin 按的时候屏幕是不是会闪一下？",
		PayloadRendered: `@<a href="/member/Sunyin">Sunyin</a> 按的时候屏幕是不是会闪一下？`,
	}
	got := Snippet(it)
	if got != "@Sunyin 按的时候屏幕是不是会闪一下？" {
		t.Fatalf("Snippet = %q; want the plain payload without the stray space", got)
	}

	// A payload that is just a path must fall back to the rendered body.
	it2 := v2ex.Notification{Payload: "/t/123#reply1", PayloadRendered: `@<a href="/member/x">x</a> 正文`}
	if got := Snippet(it2); got != "@ x 正文" {
		t.Fatalf("Snippet fallback = %q", got)
	}
}

func TestTopicIDFromFullURL(t *testing.T) {
	it := v2ex.Notification{Payload: "https://www.v2ex.com/t/999"}
	if got := TopicID(it); got != 999 {
		t.Fatalf("TopicID = %d, want 999", got)
	}
	if got := TopicID(v2ex.Notification{Text: "回复了你的主题"}); got != 0 {
		t.Fatalf("TopicID without link = %d, want 0", got)
	}
}

// A reply's payload is the other member's message, not a link. V2EX's own
// sample notification quotes a ruby-china.org/topics/... URL there; reading
// the topic id from the payload sent the reader to that unrelated topic.
func TestTopicIDIgnoresLinksInsidePayload(t *testing.T) {
	it := v2ex.Notification{
		Text:            `<a href="/member/lidashuang"><strong>lidashuang</strong></a> 在 <a href="/t/1093077#reply5" class="topic-link">学习 Django 还有必要吗</a> 里回复了你`,
		Payload:         "可以试试 rails https://ruby-china.org/topics/43935\r\nRuby 三年后，仍在热爱 Ruby",
		PayloadRendered: `可以试试 rails <a href="https://ruby-china.org/topics/43935">https://ruby-china.org/topics/43935</a><br />Ruby 三年后，仍在热爱 Ruby`,
	}
	if got := TopicID(it); got != 1093077 {
		t.Fatalf("TopicID = %d, want 1093077", got)
	}

	card := BuildCard([]v2ex.Notification{it}, nil)
	div, ok := card.Elements[0].(*DivElement)
	if !ok {
		t.Fatalf("first element is %T, want *DivElement", card.Elements[0])
	}
	if div.Extra == nil || div.Extra.URL != "https://www.v2ex.com/t/1093077#reply5" {
		t.Fatalf("unexpected button: %+v", div.Extra)
	}
}

func TestBuildCardSingle(t *testing.T) {
	items := []v2ex.Notification{{
		ID:              1,
		Text:            replyText,
		Payload:         "/t/555#reply1",
		PayloadRendered: "内容内容",
		Member:          v2ex.Member{Username: "somebody"},
	}}

	card := BuildCard(items, map[int]string{555: "关于 xxx 的讨论"})
	if card.Header == nil {
		t.Fatal("missing header")
	}
	if card.Header.Title.Content != "💬 V2EX · 回复了你" {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}
	if card.Header.Template != "blue" {
		t.Fatalf("unexpected template %q", card.Header.Template)
	}
	if len(card.Elements) != 2 {
		t.Fatalf("expected div + note, got %d elements", len(card.Elements))
	}

	div, ok := card.Elements[0].(*DivElement)
	if !ok {
		t.Fatalf("first element is %T, want *DivElement", card.Elements[0])
	}
	if div.Text == nil || !strings.Contains(div.Text.Content, "@somebody") {
		t.Fatalf("unexpected div content: %+v", div.Text)
	}
	if !strings.Contains(div.Text.Content, "关于 xxx 的讨论") {
		t.Fatalf("topic title missing: %q", div.Text.Content)
	}
	if div.Extra == nil || div.Extra.URL != "https://www.v2ex.com/t/555#reply28" {
		t.Fatalf("unexpected button: %+v", div.Extra)
	}
}

func TestBuildCardAggregatesAndTruncates(t *testing.T) {
	items := make([]v2ex.Notification, 0, 12)
	for i := 0; i < 12; i++ {
		items = append(items, v2ex.Notification{
			ID:     i + 1,
			Text:   replyText,
			Member: v2ex.Member{Username: "u"},
		})
	}
	card := BuildCard(items, nil)
	if card.Header.Title.Content != "💬 V2EX · 12 条回复" {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}

	// maxCardItems divs + (maxCardItems-1) hrs + 1 note
	wantElements := maxCardItems + (maxCardItems - 1) + 1
	if len(card.Elements) != wantElements {
		t.Fatalf("expected %d elements, got %d", wantElements, len(card.Elements))
	}
	note, ok := card.Elements[len(card.Elements)-1].(*NoteElement)
	if !ok {
		t.Fatalf("last element is %T, want *NoteElement", card.Elements[len(card.Elements)-1])
	}
	if !strings.Contains(note.Elements[0].Content, "还有 2 条未显示") {
		t.Fatalf("unexpected note %q", note.Elements[0].Content)
	}
}

func TestCardMarshalsToValidJSON(t *testing.T) {
	card := BuildCard([]v2ex.Notification{{
		ID:     1,
		Text:   mentionText,
		Member: v2ex.Member{Username: "bob"},
	}}, nil)
	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded["header"].(map[string]any)["template"] != "orange" {
		t.Fatalf("unexpected card JSON: %s", b)
	}
}

func TestBuildCheckinCard(t *testing.T) {
	at := time.Date(2026, 10, 2, 6, 0, 5, 0, time.Local)
	entries := []CheckinEntry{
		{Site: "V2EX", OK: true, Detail: "获得 18 铜币"},
		{Site: "2libra", OK: false, Detail: "Cookie 已失效（HTTP 401）"},
	}

	card := BuildCheckinCard(entries, at)
	if card.Header == nil || card.Header.Template != "orange" {
		t.Fatalf("unexpected header: %+v", card.Header)
	}
	if !strings.Contains(card.Header.Title.Content, "1/2") {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}

	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(b)
	for _, want := range []string{"V2EX", "获得 18 铜币", "2libra", "HTTP 401", `"tag":"column_set"`, "站点", "结果", "签到时间 2026-10-02 06:00:05"} {
		if !strings.Contains(body, want) {
			t.Errorf("card missing %q:\n%s", want, body)
		}
	}
}

func TestBuildCheckinCardAllSuccess(t *testing.T) {
	entries := []CheckinEntry{
		{Site: "V2EX", OK: true, Detail: "今日已签过"},
		{Site: "2libra", OK: true, Detail: "签到成功"},
	}
	card := BuildCheckinCard(entries, time.Now())
	if card.Header.Template != "green" || !strings.Contains(card.Header.Title.Content, "全部成功") {
		t.Fatalf("unexpected header: %+v", card.Header)
	}
}

func TestBuildCheckinCardSingleSite(t *testing.T) {
	card := BuildCheckinCard([]CheckinEntry{{Site: "V2EX", OK: true, Detail: ""}}, time.Now())
	if card.Header.Title.Content != "✅ 每日签到 · V2EX" {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}
	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(b), "无详情") {
		t.Fatalf("empty detail should fall back: %s", b)
	}
}

func TestBuildStartupCard(t *testing.T) {
	at := time.Date(2026, 9, 29, 15, 30, 0, 0, time.Local)
	card := BuildStartupCard([]string{"版本: 1.2.3", "账号: @tester (id 1)"}, at)

	if card.Header == nil || card.Header.Template != "green" {
		t.Fatalf("unexpected header: %+v", card.Header)
	}
	if card.Header.Title.Content != "🟢 forum-keeper 已启动" {
		t.Fatalf("unexpected title %q", card.Header.Title.Content)
	}
	if len(card.Elements) != 2 {
		t.Fatalf("expected body + note, got %d elements", len(card.Elements))
	}
	div, ok := card.Elements[0].(*DivElement)
	if !ok {
		t.Fatalf("first element is %T", card.Elements[0])
	}
	// plain_text keeps paths and usernames safe from lark_md parsing.
	if div.Text.Tag != "plain_text" {
		t.Fatalf("startup body should be plain_text, got %q", div.Text.Tag)
	}
	if !strings.Contains(div.Text.Content, "版本: 1.2.3") || !strings.Contains(div.Text.Content, "@tester") {
		t.Fatalf("unexpected body %q", div.Text.Content)
	}

	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(b), "启动时间 2026-09-29 15:30:00") {
		t.Fatalf("unexpected card JSON: %s", b)
	}
}

func TestBuildSiteMessagesCard(t *testing.T) {
	messages := []SiteMessage{{
		Site:  "HDSky",
		Title: "账号安全提醒",
		Date:  "2026-10-23 09:00:00",
		Body:  "第一行\n第二行 <b>不是标签</b>",
		URL:   "https://hdsky.me/messages.php?action=viewmessage&id=42",
	}}
	card := BuildSiteMessagesCard(messages, time.Now())
	if card.Header == nil || !strings.Contains(card.Header.Title.Content, "HDSky") {
		t.Fatalf("header = %+v", card.Header)
	}
	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(b)
	if !strings.Contains(body, "账号安全提醒") || !strings.Contains(body, "第一行") {
		t.Fatalf("message missing: %s", body)
	}
	// The body is plain_text; angle brackets are data, not markup.
	if !strings.Contains(body, "不是标签") {
		t.Fatalf("body missing: %s", body)
	}
	if strings.Contains(body, `"tag":"lark_md"`) {
		t.Fatalf("message body must not use lark_md: %s", body)
	}
}

func TestCleanCheckinDetail(t *testing.T) {
	cases := map[string]string{
		`请求失败：Get "https://www.v2ex.com/mission/daily": dial tcp [2a03:2880::1]:443: i/o timeout`: "请求失败：网络超时",
		`签到请求失败：dial tcp 1.2.3.4:443: i/o timeout`:                                                "签到请求失败：网络超时",
		`dial tcp 1.2.3.4:443: connect: connection refused`:                                       "连接被拒绝",
		`dial tcp: lookup example.com: no such host`:                                              "域名解析失败",
		`Cookie 已失效或无权限（HTTP 401）`:                                                                "Cookie 已失效或无权限（HTTP 401）",
	}
	for in, want := range cases {
		if got := cleanCheckinDetail(in); got != want {
			t.Errorf("cleanCheckinDetail(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cleanCheckinDetail(strings.Repeat("长", 200)); len([]rune(got)) > 101 {
		t.Fatalf("detail was not truncated: %d runes", len([]rune(got)))
	}
}

func TestBuildCheckinCardCompact(t *testing.T) {
	entries := []CheckinEntry{
		{Site: "V2EX", OK: false, Detail: `请求失败：Get "https://www.v2ex.com/mission/daily": dial tcp [2a03:2880:f10d:183:face:b00c:0:25de]:443: i/o timeout`},
		{Site: "学校", OK: true, Detail: "今日已签到"},
		{Site: "CarPT", OK: true, Detail: "签到成功（获得 10 魔力值）"},
	}
	card := BuildCheckinCard(entries, time.Now())
	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(b)
	if strings.Contains(body, "https://") || strings.Contains(body, "2a03:") {
		t.Fatalf("raw transport error leaked into card:\n%s", body)
	}
	for _, want := range []string{"V2EX", "请求失败：网络超时", "学校", "今日已签到", "CarPT", "签到成功"} {
		if !strings.Contains(body, want) {
			t.Fatalf("card missing %q:\n%s", want, body)
		}
	}
	if strings.Count(body, `"tag":"column_set"`) < 4 {
		t.Fatalf("expected header + one row per site:\n%s", body)
	}
	if !strings.Contains(body, "签到成功（获得 10 魔力值）") {
		t.Fatalf("full detail was clipped:\n%s", body)
	}
}

// A reply's text is written by another V2EX user. lark_md would render an
// injected link or <at id=all> inside the group card, so notifications must be
// plain_text.
func TestBuildCardRendersNotificationAsPlainText(t *testing.T) {
	it := v2ex.Notification{
		ID:      1,
		Text:    replyText,
		Member:  v2ex.Member{Username: "alice"},
		Payload: "[点我](https://evil.example) <at id=all></at> **加粗**",
	}
	card := BuildCard([]v2ex.Notification{it}, nil)
	b, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	body := string(b)
	if strings.Contains(body, `"tag":"lark_md"`) {
		t.Fatalf("notification card must not use lark_md: %s", body)
	}
	if !strings.Contains(body, "[点我](https://evil.example)") {
		t.Fatalf("plain text content should be preserved verbatim: %s", body)
	}
	el, ok := card.Elements[0].(*DivElement)
	if !ok {
		t.Fatalf("first element is %T, want *DivElement", card.Elements[0])
	}
	if el.Text.Tag != "plain_text" {
		t.Fatalf("notification body is %q, want plain_text", el.Text.Tag)
	}
}

func TestBuildLibraCard(t *testing.T) {
	level := 1
	items := []libra.Notification{
		{
			ID:        "n1",
			Type:      "reply",
			CreatedAt: "2026-11-11T10:00:00.000Z",
			FromUser:  &libra.User{Username: "bob"},
			Payload: libra.NotificationPayload{
				PostTitle:    "关于签到",
				PostShortID:  "a1b2c3d4",
				PostNodeSlug: "work",
				CommentID:    "c1",
				CommentText:  "你试过新的接口吗？",
				CommentLevel: &level,
			},
		},
		{
			ID:       "n2",
			Type:     "get_reward",
			FromUser: &libra.User{Username: "carol"},
			Payload: libra.NotificationPayload{
				PostTitle:  "帖子标题",
				RewardType: "POST",
				Amount:     20,
			},
		},
	}
	card := BuildLibraCard(items, "https://2libra.com", time.Now())
	body, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{
		"2libra", "回复", "@bob 回复了你的评论", "关于签到", "你试过新的接口吗？",
		"打赏了你的帖子（+20 金币）", "https://2libra.com/post/work/a1b2c3d4?commentId=c1",
		`"tag":"plain_text"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("card missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(string(body), "lark_md") {
		t.Errorf("2libra card must not use lark_md:\n%s", body)
	}
}

func TestBuildLibraCardCapsItems(t *testing.T) {
	items := make([]libra.Notification, 12)
	for i := range items {
		items[i] = libra.Notification{ID: "id", Type: "system"}
	}
	card := BuildLibraCard(items, "https://2libra.com", time.Now())
	body, _ := json.Marshal(card)
	if !strings.Contains(string(body), "还有 2 条未显示") {
		t.Errorf("missing truncation note:\n%s", body)
	}
}

func TestBuildLibraCardSystemAndPandora(t *testing.T) {
	items := []libra.Notification{
		{
			ID:       "s1",
			Type:     "system",
			FromUser: &libra.User{Username: "系统助手"},
			Payload: libra.NotificationPayload{
				ClientName: "维护助手",
				Message:    "今晚 23:00 维护",
				PostTitle:  "公告",
			},
		},
		{
			ID:   "p1",
			Type: "pandora",
			Payload: libra.NotificationPayload{
				EventTitle: "头像翻转",
				Message:    "持续 24 小时",
			},
		},
	}
	body, _ := json.Marshal(BuildLibraCard(items, "https://2libra.com", time.Now()))
	for _, want := range []string{"@系统助手 系统消息", "公告", "今晚 23:00 维护", "潘多拉", "头像翻转", "持续 24 小时"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("card missing %q:\n%s", want, body)
		}
	}
}

func TestBuildLibraFollowCard(t *testing.T) {
	items := []libra.FollowItem{
		{
			Type: "post",
			Post: &libra.FollowPost{
				ID: "p1", ShortID: "s1", Title: "关注的人发了新帖",
				Author: &libra.User{Username: "alice"},
				Node:   &libra.FollowNode{Slug: "work"},
			},
		},
		{
			Type: "comment",
			Comment: &libra.FollowComment{
				ID: "c1", Content: "这是一条评论", Author: &libra.User{Username: "bob"},
				Post: &libra.FollowPost{
					ID: "p2", ShortID: "s2", Title: "被评论的帖子",
					Node: &libra.FollowNode{Slug: "life"},
				},
			},
		},
	}
	body, err := json.Marshal(BuildLibraFollowCard(items, "https://2libra.com", time.Now()))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{
		"2libra", "关注流", "@alice 发布了新帖", "关注的人发了新帖",
		"@bob 发表了评论", "被评论的帖子", "这是一条评论",
		"https://2libra.com/post/work/s1",
		"https://2libra.com/post/life/s2?commentId=c1",
		`"tag":"plain_text"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("card missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(string(body), "lark_md") {
		t.Errorf("follow card must not use lark_md:\n%s", body)
	}
}
