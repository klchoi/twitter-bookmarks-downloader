package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// videoEmbedURL matches the quoted-video expanded_url X puts on a bookmark
// whose video lives on another post: x.com/<user>/status/<source_id>/video/1.
// The GraphQL Bookmarks response carries NO media for these, so tbd saves the
// bookmark with zero media rows. When the source post is alive X inlines its
// media into the bookmark's extended_entities (with source_status_id_str) and
// the normal sync path handles it; when the source is gone there is nothing to
// fetch. This report lists bookmarks that reference a video/1 URL but have no
// media row, with the source id extracted, so the owner can retry the ones
// whose source may still be alive (e.g. logged-out tombstone gate) using
// their logged-in session.
var videoEmbedRe = regexp.MustCompile(`x\.com/[^/\"'\s]+/status/(\d+)/video/1`)

type VideoEmbedInfo struct {
	BookmarkID   string   `json:"bookmark_id"`
	PermanentURL string   `json:"permanent_url"`
	SourceID     string   `json:"source_id"`
	SourceURL    string   `json:"source_url"`
	ExpandedURL  string   `json:"expanded_url"`
	CardMediaIDs []string `json:"card_media_ids"`
}

// FindVideoEmbedsNoMedia returns bookmarks whose RawJSON references an
// embedded video from another post but that have no media row.
func FindVideoEmbedsNoMedia() ([]VideoEmbedInfo, error) {
	type row struct {
		ID           string
		PermanentURL string
		RawJSON      string
	}
	var rows []row
	// LEFT JOIN + IS NULL keeps only tweets with zero media rows.
	err := DB.Table("tweets").
		Select("tweets.id, tweets.permanent_url, tweets.raw_json").
		Joins("LEFT JOIN media ON media.tweet_id = tweets.id").
		Where("tweets.raw_json LIKE ?", "%/video/1%").
		Where("media.tweet_id IS NULL").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	var out []VideoEmbedInfo
	for _, r := range rows {
		m := videoEmbedRe.FindStringSubmatch(r.RawJSON)
		if len(m) < 2 {
			continue
		}
		sourceID := m[1]
		// Card media-entity ids attached to the BOOKMARK itself: if every
		// bookmark in a spam cluster carries the same media id, one recovered
		// mp4 serves the whole cluster.
		out = append(out, VideoEmbedInfo{
			BookmarkID:   r.ID,
			PermanentURL: r.PermanentURL,
			SourceID:     sourceID,
			SourceURL:    "https://x.com/i/status/" + sourceID,
			ExpandedURL:  m[0],
			CardMediaIDs: bookmarkCardMediaIDs(r.RawJSON),
		})
	}
	return out, nil
}

// bookmarkCardMediaIDs extracts video identity from the BOOKMARK's own
// card: nested card names, media_entities keys, and any direct mp4 URLs.
// Same media id across bookmarks means one recovered file serves them all.
func bookmarkCardMediaIDs(raw string) []string {
	var res struct {
		Card struct {
			Legacy struct {
				Name           string `json:"name"`
				BindingValues []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"string_value"`
						Card        *struct {
							Legacy struct {
								Name           string `json:"name"`
								BindingValues []struct {
									Key   string `json:"key"`
									Value struct {
										StringValue string `json:"string_value"`
									} `json:"value"`
								} `json:"binding_values"`
							} `json:"legacy"`
						} `json:"card"`
					} `json:"value"`
				} `json:"binding_values"`
			} `json:"legacy"`
		} `json:"card"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return nil
	}
	var out []string
	out = append(out, "card="+res.Card.Legacy.Name)
	for _, b := range res.Card.Legacy.BindingValues {
		if b.Value.Card != nil {
			out = append(out, "nested="+b.Value.Card.Legacy.Name)
			for _, nb := range b.Value.Card.Legacy.BindingValues {
				for _, m := range mp4sFromString(nb.Value.StringValue) {
					out = append(out, "mp4media="+m.MediaID)
				}
			}
		}
		for _, m := range mp4sFromString(b.Value.StringValue) {
			out = append(out, "mp4media="+m.MediaID)
		}
	}
	return out
}
// HealGarbageMedia deletes media rows whose URL is not a URL at all (a
// JSON blob saved by an early card-video version's suffix bug). They can
// never download; without this they sit in the retry queue and fail loudly.
func HealGarbageMedia() {
	res := DB.Where("url LIKE ?", "{%").Delete(&MediaModel{})
	if res.Error == nil && res.RowsAffected > 0 {
		PrintInfoF("[Heal] removed %d garbage media rows", res.RowsAffected)
	}
}
// LogVideoEmbedReport prints the report to stdout (visible via `fune logs`)
// at startup. Small (a few hundred rows max), one line each.
func LogVideoEmbedReport() {
	embeds, err := FindVideoEmbedsNoMedia()
	if err != nil {
		PrintError(err)
		return
	}
	PrintInfoF("[EmbedReport] %d bookmarks embed a video/1 URL with no media row", len(embeds))
	for _, e := range embeds {
		PrintInfoF("[EmbedReport] bookmark=%s source=%s cardmedia=[%s] %s", e.BookmarkID, e.SourceID, strings.Join(e.CardMediaIDs, ","), e.PermanentURL)
	}
}

func handleReportEmbeds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	embeds, err := FindVideoEmbedsNoMedia()
	if err != nil {
		http.Error(w, "DB query failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(embeds)
}
