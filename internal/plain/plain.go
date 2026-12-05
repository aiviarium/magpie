// Package plain turns the text people write into the plain text of a notification's body, which a client shows as it
// is: it has no markup to render.
package plain

import (
	"regexp"
	"strings"
)

// link is a Markdown link or image: [text](target), or ![alt](target).
var link = regexp.MustCompile(`!?\[([^\]]*)\]\(([^)\s]*)\)`)

// FromMarkdown is a Markdown text as plain text: a link or image reads as its text, and a link to a person
// (user://…) as @name. The rest of the text stays as written.
func FromMarkdown(s string) string {
	return link.ReplaceAllStringFunc(s, func(m string) string {
		parts := link.FindStringSubmatch(m)
		text, target := parts[1], parts[2]
		if strings.HasPrefix(strings.ToLower(target), "user://") {
			return "@" + strings.TrimPrefix(text, "@")
		}
		if text == "" {
			return target
		}
		return text
	})
}
