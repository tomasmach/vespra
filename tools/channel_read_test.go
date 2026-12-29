package tools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tomasmach/vespra/tools"
)

// fakeChannel serves messages, given as extra JSON fields, one second apart
// from start on, and pages them like Discord.
func fakeChannel(t *testing.T, start time.Time, messages []string) *tools.Registry {
	t.Helper()
	ids := make([]int64, len(messages))
	for i := range messages {
		ids[i] = (start.Add(time.Duration(i)*time.Second).UnixMilli() - 1420070400000) << 22
	}
	return fakeDiscord(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/channels/channel1/messages") {
			t.Errorf("unexpected request %s", r.URL)
		}
		before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		if err != nil {
			before = 1 << 62
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		var page []string
		for i, id := range slices.Backward(ids) {
			if id < before && len(page) < limit {
				sent := start.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
				page = append(page, fmt.Sprintf(`{"id":"%d","timestamp":%q,%s}`, id, sent, messages[i]))
			}
		}
		fmt.Fprintf(w, "[%s]", strings.Join(page, ","))
	})
}

func TestSearchMessagesReadsWholeTimeRange(t *testing.T) {
	start := time.Date(2026, 12, 29, 15, 31, 0, 0, time.Local)
	const alszak, kiro = `"author":{"id":"1","username":"alszak","global_name":"Alszak"}`, `"author":{"id":"2","username":"kiro"}`
	messages := []string{
		alszak + `,"content":"čau <@2>\n<:KEKW:123>","mentions":[{"id":"2","username":"kiro"}],"reactions":[{"count":3,"emoji":{"name":"x"}}]`,
		kiro + `,"content":"","attachments":[{"id":"a","filename":"a.png","content_type":"image/png"}],"referenced_message":{"id":"9",` + alszak + `}`,
		kiro + `,"content":""`,
	}
	for i := range 240 {
		messages = append(messages, kiro+fmt.Sprintf(`,"content":"zpráva %d."`, i))
	}
	reg := fakeChannel(t, start, messages)

	result, err := reg.Dispatch(context.Background(), "search_messages", json.RawMessage(`{"after":"2026-12-29 15:31","before":"2026-12-29 15:35","oldest_first":true}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"All 239 messages",
		"People: Alszak (<@1>), kiro (<@2>)\n",
		"2026-12-29\n15:31 Alszak: čau @kiro :KEKW: [3 reactions]\n15:31 kiro to Alszak: [image]\n15:31 kiro: zpráva 0.\n",
		"15:34 kiro: zpráva 236.\n",
	} {
		if !strings.Contains(result, want) {
			t.Errorf("result lacks %q:\n%.600s", want, result)
		}
	}
	if strings.Contains(result, "zpráva 237.") {
		t.Error("result has a message sent at the before time")
	}
}

func TestSearchMessagesReadKeepsNewestMessages(t *testing.T) {
	start := time.Date(2026, 12, 29, 8, 0, 0, 0, time.Local)
	var messages []string
	for i := range 700 {
		messages = append(messages, fmt.Sprintf(`"author":{"id":"2","username":"kiro"},"content":"zpráva %d. %s"`, i, strings.Repeat("a", 300)))
	}
	reg := fakeChannel(t, start, messages)
	read := func() string {
		t.Helper()
		result, err := reg.Dispatch(context.Background(), "search_messages", json.RawMessage(`{"after":"2026-12-29 08:00"}`))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	first := read()
	if !strings.HasPrefix(first, "Only the newest ") || !strings.Contains(first, "zpráva 699.") || strings.Contains(first, "zpráva 0.") || !strings.Contains(first, "\n2026-12-29\n08:") {
		t.Errorf("result does not keep just the newest messages: %.300s", first)
	}
	if length := utf8.RuneCountInString(first); length < 110000 || length > 125000 {
		t.Errorf("result has %d characters", length)
	}
	if second := read(); !strings.HasPrefix(second, "You cannot read more") {
		t.Errorf("second read returned %.300s", second)
	}
}
