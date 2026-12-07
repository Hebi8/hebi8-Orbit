package rss

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
	"github.com/Hebi8/hebi8-Orbit/busd/internal/store"
)

// ParsedFeed holds normalized metadata and items parsed from an RSS 2.0 or Atom 1.0 document.
type ParsedFeed struct {
	Format string // "rss" or "atom"
	Title  string
	Items  []store.FeedItemInput
}

type rssDoc struct {
	XMLName xml.Name   `xml:"rss"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title string    `xml:"title"`
	Items []rssItem `xml:"item"`
}

type rssItem struct {
	Title          string `xml:"title"`
	Link           string `xml:"link"`
	Description    string `xml:"description"`
	ContentEncoded string `xml:"http://purl.org/rss/1.0/modules/content/ encoded"`
	GUID           string `xml:"guid"`
	PubDate        string `xml:"pubDate"`
	DCDate         string `xml:"http://purl.org/dc/elements/1.1/ date"`
	Author         string `xml:"author"`
	Categories     []string `xml:"category"`
}

type atomDoc struct {
	XMLName xml.Name    `xml:"feed"`
	Title   string      `xml:"title"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID         string         `xml:"id"`
	Title      string         `xml:"title"`
	Links      []atomLink     `xml:"link"`
	Summary    string         `xml:"summary"`
	Content    string         `xml:"content"`
	Updated    string         `xml:"updated"`
	Published  string         `xml:"published"`
	AuthorName string         `xml:"author>name"`
	Categories []atomCategory `xml:"category"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

type atomCategory struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

// ParseFeed parses an RSS 2.0 (<rss><channel><item>) or Atom 1.0 (<feed><entry>) XML document.
// Returned items are ordered oldest-first so feed_items.item_seq increases chronologically.
func ParseFeed(data []byte) (ParsedFeed, error) {
	root, err := detectRootElement(data)
	if err != nil {
		return ParsedFeed{}, fmt.Errorf("detect feed root element: %w", err)
	}

	switch strings.ToLower(root) {
	case "rss":
		return parseRSS2(data)
	case "feed":
		return parseAtom1(data)
	default:
		return ParsedFeed{}, fmt.Errorf("unsupported feed root element <%s>", root)
	}
}

func detectRootElement(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Entity = xml.HTMLEntity
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return "", fmt.Errorf("empty XML document")
			}
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

func parseRSS2(data []byte) (ParsedFeed, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Entity = xml.HTMLEntity
	var doc rssDoc
	if err := dec.Decode(&doc); err != nil {
		return ParsedFeed{}, fmt.Errorf("decode RSS 2.0: %w", err)
	}

	items := make([]store.FeedItemInput, 0, len(doc.Channel.Items))
	// Reverse order so oldest items get lower item_seq values.
	for i := len(doc.Channel.Items) - 1; i >= 0; i-- {
		it := doc.Channel.Items[i]
		title := cleanText(it.Title, 512)
		summary := cleanText(it.Description, 4096)
		if summary == "" {
			summary = cleanText(it.ContentEncoded, 4096)
		}
		link := strings.TrimSpace(it.Link)
		dateRaw := strings.TrimSpace(it.PubDate)
		if dateRaw == "" {
			dateRaw = strings.TrimSpace(it.DCDate)
		}
		pubMs := parseFeedTime(dateRaw)

		dedup := strings.TrimSpace(it.GUID)
		if dedup == "" {
			dedup = link
		}
		if dedup == "" {
			dedup = fallbackDedupKey(title, pubMs, summary)
		}

		payloadMap := map[string]any{"format": "rss"}
		if a := strings.TrimSpace(it.Author); a != "" {
			payloadMap["author"] = a
		}
		if len(it.Categories) > 0 {
			var cats []string
			for _, c := range it.Categories {
				if t := strings.TrimSpace(c); t != "" {
					cats = append(cats, t)
				}
			}
			if len(cats) > 0 {
				payloadMap["categories"] = cats
			}
		}
		payloadBytes, _ := json.Marshal(payloadMap)

		items = append(items, store.FeedItemInput{
			DedupKey:    dedup,
			Title:       title,
			Summary:     summary,
			URL:         link,
			Severity:    model.SeverityInfo,
			Payload:     payloadBytes,
			PublishedAt: pubMs,
		})
	}

	return ParsedFeed{
		Format: "rss",
		Title:  cleanText(doc.Channel.Title, 256),
		Items:  items,
	}, nil
}

func parseAtom1(data []byte) (ParsedFeed, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Entity = xml.HTMLEntity
	var doc atomDoc
	if err := dec.Decode(&doc); err != nil {
		return ParsedFeed{}, fmt.Errorf("decode Atom 1.0: %w", err)
	}

	items := make([]store.FeedItemInput, 0, len(doc.Entries))
	for i := len(doc.Entries) - 1; i >= 0; i-- {
		e := doc.Entries[i]
		title := cleanText(e.Title, 512)
		summary := cleanText(e.Summary, 4096)
		if summary == "" {
			summary = cleanText(e.Content, 4096)
		}
		link := pickAtomLink(e.Links)
		dateRaw := strings.TrimSpace(e.Published)
		if dateRaw == "" {
			dateRaw = strings.TrimSpace(e.Updated)
		}
		pubMs := parseFeedTime(dateRaw)

		dedup := strings.TrimSpace(e.ID)
		if dedup == "" {
			dedup = link
		}
		if dedup == "" {
			dedup = fallbackDedupKey(title, pubMs, summary)
		}

		payloadMap := map[string]any{"format": "atom"}
		if a := strings.TrimSpace(e.AuthorName); a != "" {
			payloadMap["author"] = a
		}
		if len(e.Categories) > 0 {
			var cats []string
			for _, c := range e.Categories {
				if lbl := strings.TrimSpace(c.Label); lbl != "" {
					cats = append(cats, lbl)
				} else if term := strings.TrimSpace(c.Term); term != "" {
					cats = append(cats, term)
				}
			}
			if len(cats) > 0 {
				payloadMap["categories"] = cats
			}
		}
		payloadBytes, _ := json.Marshal(payloadMap)

		items = append(items, store.FeedItemInput{
			DedupKey:    dedup,
			Title:       title,
			Summary:     summary,
			URL:         link,
			Severity:    model.SeverityInfo,
			Payload:     payloadBytes,
			PublishedAt: pubMs,
		})
	}

	return ParsedFeed{
		Format: "atom",
		Title:  cleanText(doc.Title, 256),
		Items:  items,
	}, nil
}

func pickAtomLink(links []atomLink) string {
	var fallback string
	for _, l := range links {
		href := strings.TrimSpace(l.Href)
		if href == "" {
			continue
		}
		rel := strings.ToLower(strings.TrimSpace(l.Rel))
		if rel == "" || rel == "alternate" {
			return href
		}
		if fallback == "" {
			fallback = href
		}
	}
	return fallback
}

var feedTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 MST",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02 15:04:05 -0700",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseFeedTime(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	for _, layout := range feedTimeLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func fallbackDedupKey(title string, pubMs int64, summary string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + strconv.FormatInt(pubMs, 10) + "\x00" + summary))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func cleanText(raw string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	return string(runes[:maxRunes-1]) + "…"
}
