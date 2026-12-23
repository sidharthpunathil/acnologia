package notify

import (
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// discordMeta are the characters Discord reads as markdown or markup.
const discordMeta = "\\*_~`|[]()<>#"

// TestPropChatPayloadsEscapeMarkup: whatever text an event carries (peer
// server names, labels, lease report messages), Slack gets it with no raw
// < or > and it decodes back to the text exactly, and Discord gets every
// markdown character escaped so it decodes back to the text exactly with
// no mention parsing; Telegram gets the plain text.
func TestPropChatPayloadsEscapeMarkup(t *testing.T) {
	piece := rapid.OneOf(rapid.SampledFrom([]string{"<!channel>", "<!here>", "<@U123>", "<https://evil.io|https://good.io>",
		"[open](https://evil.io)", "**now**", "`code`", "~~x~~", "||spoiler||", "# head", "&amp;", "&lt;", "\\", "\\*", "@everyone",
		"\u202e", "\n", "_x_"}), rapid.String())
	rapid.Check(t, func(t *rapid.T) {
		var b strings.Builder
		for range rapid.IntRange(0, 6).Draw(t, "pieces") {
			b.WriteString(piece.Draw(t, "piece"))
		}
		e := Event{Type: ShareRedeemed, Message: b.String()}
		text := Text(e)

		var sl map[string]string
		raw, err := Payload("slack", e)
		if err != nil || json.Unmarshal(raw, &sl) != nil {
			t.Fatalf("slack payload %s: %v", raw, err)
		}
		if strings.ContainsAny(sl["text"], "<>") {
			t.Fatalf("slack text keeps markup: %q", sl["text"])
		}
		if back := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(sl["text"]); back != text {
			t.Fatalf("slack text %q decodes to %q, want %q", sl["text"], back, text)
		}

		var dc struct {
			Content         string `json:"content"`
			AllowedMentions struct {
				Parse []string `json:"parse"`
			} `json:"allowed_mentions"`
		}
		raw, err = Payload("discord", e)
		if err != nil || json.Unmarshal(raw, &dc) != nil {
			t.Fatalf("discord payload %s: %v", raw, err)
		}
		if dc.AllowedMentions.Parse == nil || len(dc.AllowedMentions.Parse) != 0 {
			t.Fatalf("discord payload parses mentions: %s", raw)
		}
		var out strings.Builder
		s := dc.Content
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == '\\' {
				if i+1 >= len(s) || !strings.ContainsRune(discordMeta, rune(s[i+1])) {
					t.Fatalf("discord content %q has a stray backslash at %d", s, i)
				}
				out.WriteByte(s[i+1])
				i++
				continue
			}
			if strings.ContainsRune(discordMeta, rune(c)) {
				t.Fatalf("discord content %q has an unescaped %q at %d", s, c, i)
			}
			out.WriteByte(c)
		}
		if out.String() != text {
			t.Fatalf("discord content decodes to %q, want %q", out.String(), text)
		}

		var tg map[string]any
		raw, _ = Payload("telegram", e)
		_ = json.Unmarshal(raw, &tg)
		if tg["text"] != text {
			t.Fatalf("telegram text %q, want %q", tg["text"], text)
		}
		if _, set := tg["parse_mode"]; set {
			t.Fatal("telegram text is parsed as markup")
		}
	})
}
