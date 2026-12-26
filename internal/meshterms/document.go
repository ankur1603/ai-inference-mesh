// Package meshterms supplies the same usage document to both app interfaces.
package meshterms

import (
	_ "embed"
	"strings"
)

//go:embed acceptable-use.md
var usagePolicy string

//go:embed personal-use-license.md
var personalUseLicense string

type Section struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type Document struct {
	Title    string    `json:"title"`
	Notice   string    `json:"notice"`
	Sections []Section `json:"sections"`
}

func Documents() []Document {
	return []Document{parseDocument(personalUseLicense), parseDocument(usagePolicy)}
}

func parseDocument(markdown string) Document {
	heading, content, _ := strings.Cut(strings.TrimSpace(markdown), "\n")
	intro, sections, _ := strings.Cut(content, "\n## ")
	doc := Document{Title: strings.TrimPrefix(heading, "# "), Notice: strings.TrimSpace(intro)}
	for _, section := range strings.Split(sections, "\n## ") {
		title, body, found := strings.Cut(section, "\n")
		if found {
			doc.Sections = append(doc.Sections, Section{Title: title, Body: strings.TrimSpace(body)})
		}
	}
	return doc
}
