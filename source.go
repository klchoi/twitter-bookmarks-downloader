package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// noMediaDumps caps full-JSON dumps per process lifetime.
var noMediaDumps int

// handleDebugTweet returns a tweet's text plus every video variant URL
// found in its stored RawJSON (extended_entities), so an operator can pick
// a smaller variant when the best one won't survive the network path.
func handleDebugTweet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	var tweet TweetModel
	if err := DB.First(&tweet, "id = ?", id).Error; err != nil {
		http.Error(w, "Unknown tweet", http.StatusNotFound)
		return
	}
	var res struct {
		Legacy struct {
			FullText string `json:"full_text"`
			ExtendedEntities struct {
				Media []struct {
					IDStr     string `json:"id_str"`
					Type      string `json:"type"`
					VideoInfo struct {
						Variants []struct {
							Bitrate     int    `json:"bitrate"`
							ContentType string `json:"content_type"`
							URL         string `json:"url"`
						} `json:"variants"`
					} `json:"video_info"`
				} `json:"media"`
			} `json:"extended_entities"`
		} `json:"legacy"`
	}
	type variant struct {
		MediaID     string `json:"media_id"`
		Type        string `json:"type"`
		Bitrate     int    `json:"bitrate"`
		ContentType string `json:"content_type"`
		URL         string `json:"url"`
	}
	var variants []variant
	if err := json.Unmarshal([]byte(tweet.RawJSON), &res); err == nil {
		for _, m := range res.Legacy.ExtendedEntities.Media {
			for _, v := range m.VideoInfo.Variants {
				variants = append(variants, variant{m.IDStr, m.Type, v.Bitrate, v.ContentType, v.URL})
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"id":          tweet.ID,
		"screen_name": tweet.ScreenName,
		"full_text":   tweet.FullText,
		"variants":    variants,
	})
}

// handleRepointMedia swaps a media row's URL (e.g. best variant that won't
// download for a smaller one of the same video) and requeues it.
func handleRepointMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.URL == "" {
		http.Error(w, "id and url required", http.StatusBadRequest)
		return
	}
	res := DB.Model(&MediaModel{}).Where("id = ?", req.ID).Updates(map[string]any{
		"url": req.URL, "downloaded": false, "failed": false, "retry_count": 0,
	})
	if res.RowsAffected == 0 {
		http.Error(w, "Unknown media id", http.StatusNotFound)
		return
	}
	PrintInfoF("[Repoint] media=%s url=%.90s", req.ID, req.URL)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true})
}

// LogFailedMedia lists permanently-failed and still-pending downloads with
// their URLs so an operator can see exactly what has not landed and why.
func LogFailedMedia() {
	var failed []MediaModel
	if err := DB.Where("failed = ?", true).Find(&failed).Error; err != nil {
		PrintError(err)
		return
	}
	PrintInfoF("[FailedMedia] %d permanently failed", len(failed))
	for _, m := range failed {
		PrintInfoF("[FailedMedia] id=%s tweet=%s retry=%d type=%s url=%.120s", m.ID, m.TweetID, m.RetryCount, m.Type, m.URL)
	}
	var pending []MediaModel
	if err := DB.Where("downloaded = ? AND failed = ?", false, false).Find(&pending).Error; err != nil {
		PrintError(err)
		return
	}
	PrintInfoF("[PendingMedia] %d waiting for download", len(pending))
	for _, m := range pending {
		PrintInfoF("[PendingMedia] id=%s tweet=%s retry=%d type=%s url=%.120s", m.ID, m.TweetID, m.RetryCount, m.Type, m.URL)
	}
}

// handleRetryMedia clears failed flags so the worker retries. Body:
// {"ids":[...]} or {"all":true}.
func handleRetryMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IDs []string `json:"ids"`
		All bool     `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	q := DB.Model(&MediaModel{}).Where("failed = ?", true)
	if !req.All {
		if len(req.IDs) == 0 {
			http.Error(w, "ids or all required", http.StatusBadRequest)
			return
		}
		q = q.Where("id IN ?", req.IDs)
	}
	res := q.Updates(map[string]any{"failed": false, "retry_count": 0})
	PrintInfoF("[RetryMedia] reset %d failed rows", res.RowsAffected)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true, "reset": res.RowsAffected})
}

// handleAttachURL creates a pending media row for a bookmark from an
// explicit URL (operator-supplied, e.g. a canonical video recovered for a
// cluster of dead embeds). The normal download worker picks it up.
func handleAttachURL(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		BookmarkID string `json:"bookmark_id"`
		URL        string `json:"url"`
		Type       string `json:"type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if req.BookmarkID == "" || req.URL == "" {
		http.Error(w, "bookmark_id and url required", http.StatusBadRequest)
		return
	}
	var exists int64
	if err := DB.Model(&TweetModel{}).Where("id = ?", req.BookmarkID).Count(&exists).Error; err != nil || exists == 0 {
		http.Error(w, "Unknown bookmark_id", http.StatusNotFound)
		return
	}
	typ := req.Type
	if typ == "" {
		typ = "video"
	}
	m := MediaModel{
		ID:      fmt.Sprintf("%s-attached-%d", req.BookmarkID, len(req.URL)%997),
		TweetID: req.BookmarkID,
		Type:    typ,
		URL:     req.URL,
	}
	var c int64
	DB.Model(&MediaModel{}).Where("id = ?", m.ID).Count(&c)
	if c == 0 {
		if err := DB.Create(&m).Error; err != nil {
			http.Error(w, "DB insert failed", http.StatusInternalServerError)
			return
		}
	}
	PrintInfoF("[Attach] bookmark=%s url=%.90s", req.BookmarkID, req.URL)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true, "media_id": m.ID})
}

// sync-source: attach media from a source tweet (fetched by the userscript
// with the owner's logged-in session) to an existing bookmark that embeds
// it. Bookmarks that quote another post's video arrive in the Bookmarks
// GraphQL response with NO media; when the source is gated (e.g.
// age-restricted tombstone for logged-out callers) the owner can still see
// it, so the userscript fetches TweetResultByRestId/TweetDetail for the
// source id in page context and POSTs the raw source tweet result here with
// the bookmark id it belongs to. Media rows are keyed under the bookmark,
// like the inline source_status_id_str path in parseTweet.
func handleSyncSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		BookmarkID   string          `json:"bookmark_id"`
		RequestedID  string          `json:"requested_id"`
		SourceResult json.RawMessage `json:"source_result"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}
	if req.BookmarkID == "" || len(req.SourceResult) == 0 {
		http.Error(w, "bookmark_id and source_result required", http.StatusBadRequest)
		return
	}

	// Bookmark must already exist (normal sync saved it, media-less).
	var exists int64
	if err := DB.Model(&TweetModel{}).Where("id = ?", req.BookmarkID).Count(&exists).Error; err != nil || exists == 0 {
		http.Error(w, "Unknown bookmark_id", http.StatusNotFound)
		return
	}

	// Unwrap TweetWithVisibilityResults if needed, same as ProcessSyncRaw.
	clean := req.SourceResult
	var wrap struct {
		Typename string          `json:"__typename"`
		Tweet    json.RawMessage `json:"tweet"`
	}
	if err := json.Unmarshal(req.SourceResult, &wrap); err == nil && wrap.Tweet != nil && wrap.Typename != "Tweet" {
		clean = wrap.Tweet
	}

	tm, err := parseTweet(clean)
	if err != nil {
		http.Error(w, "Unparseable source_result", http.StatusUnprocessableEntity)
		return
	}

	// The fetch must have returned the requested tweet. A stale template
	// (e.g. replaying the wrong variables) comes back as a valid but
	// unrelated tweet; attaching its video to this bookmark would misfile it.
	if req.RequestedID != "" && tm.ID != req.RequestedID {
		PrintInfoF("[SyncSource] bookmark=%s MISMATCH requested=%s returned=%s, skipped", req.BookmarkID, req.RequestedID, tm.ID)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "saved": 0, "message": "mismatched source, skipped"})
		return
	}

	media := tm.Media
	if len(media) == 0 {
		// Gated/spam sources come back text-only: no extended_entities
		// media, video hiding in the card (unified_card wrapping a nested
		// player/amplify card). Crack it open before giving up.
		media = extractCardVideo(clean, tm.ID)
		if len(media) > 0 {
			PrintInfoF("[SyncSource] bookmark=%s source=%s found %d video(s) in card", req.BookmarkID, tm.ID, len(media))
		}
	}
	if len(media) == 0 {
		// One-shot structure dump so the shape can be read from `fune logs`
		// without another browser roundtrip. Full JSON only for the first
		// few to keep logs bounded; key summary for every one.
		summary := summarizeSourceResult(req.SourceResult)
		PrintInfoF("[SyncSource] bookmark=%s source has no media: %s", req.BookmarkID, summary)
		if noMediaDumps < 3 {
			noMediaDumps++
			raw := req.SourceResult
			if len(raw) > 12000 {
				raw = raw[:12000]
			}
			PrintInfoF("[SyncSourceDump %d] bookmark=%s raw=%s", noMediaDumps, req.BookmarkID, string(raw))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"success": true, "saved": 0, "message": "source has no media"})
		return
	}

	saved := 0
	for i := range media {
		m := media[i]
		m.TweetID = req.BookmarkID
		m.Index = i
		m.Downloaded = false
		m.Failed = false
		m.RetryCount = 0
		var c int64
		DB.Model(&MediaModel{}).Where("id = ?", m.ID).Count(&c)
		if c > 0 {
			continue
		}
		if err := DB.Create(&m).Error; err == nil {
			saved++
		}
	}

	PrintInfoF("[SyncSource] bookmark=%s source=%s saved %d/%d media", req.BookmarkID, tm.ID, saved, len(media))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true, "saved": saved, "source_id": tm.ID})
}

// cardBindings mirrors X's card shape. A unified_card carries the real card
// nested under its own key: binding_values[].value.card.legacy.binding_values.
type cardBindingValue struct {
	Type        string `json:"type"`
	StringValue string `json:"string_value"`
	Card        *struct {
		Legacy struct {
			BindingValues []cardBinding `json:"binding_values"`
		} `json:"legacy"`
	} `json:"card"`
}

type cardBinding struct {
	Key   string           `json:"key"`
	Value cardBindingValue `json:"value"`
}

// extractCardVideo walks a tweet's card (including nested unified_card)
// looking for directly downloadable mp4 stream URLs. Two shapes occur:
// nested value.card objects, and a unified_card whose string_value is
// itself a JSON blob carrying media_entities with video_info variants.
// m3u8 playlists and player pages are not downloadable by the worker.
func extractCardVideo(raw json.RawMessage, sourceID string) []MediaModel {
	var res struct {
		Card struct {
			Legacy struct {
				BindingValues []cardBinding `json:"binding_values"`
			} `json:"legacy"`
		} `json:"card"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil
	}

	mp4s := []cardMP4{}
	seen := map[string]bool{}
	var walk func(binds []cardBinding, depth int)
	walk = func(binds []cardBinding, depth int) {
		if depth > 3 {
			return
		}
		for _, b := range binds {
			v := b.Value
			if v.Card != nil {
				walk(v.Card.Legacy.BindingValues, depth+1)
				continue
			}
			for _, m := range mp4sFromString(v.StringValue) {
				if !seen[m.URL] {
					seen[m.URL] = true
					mp4s = append(mp4s, m)
				}
			}
		}
	}
	walk(res.Card.Legacy.BindingValues, 0)

	var out []MediaModel
	for _, m := range mp4s {
		id := m.MediaID
		if id == "" {
			id = fmt.Sprintf("%s-card-%d", sourceID, len(out))
		} else {
			id = fmt.Sprintf("%s-%s", sourceID, id)
		}
		out = append(out, MediaModel{
			ID:   id,
			Type: "video",
			URL:  m.URL,
		})
	}
	return out
}

type cardMP4 struct {
	MediaID string
	URL     string
}

// mp4sFromString extracts downloadable mp4s from a card binding value:
// either a media_entities JSON blob (preferred, with media ids) or a bare
// direct mp4 URL. Suffix-matching the raw string is wrong: the blob embeds
// ".mp4?tag=…" mid-string, which once produced a garbage URL row.
func mp4sFromString(s string) []cardMP4 {
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "{") {
		var blob struct {
			MediaEntities map[string]struct {
				IDStr     string `json:"id_str"`
				Type      string `json:"type"`
				VideoInfo struct {
					Variants []struct {
						Bitrate     int    `json:"bitrate"`
						ContentType string `json:"content_type"`
						URL         string `json:"url"`
					} `json:"variants"`
				} `json:"video_info"`
			} `json:"media_entities"`
		}
		if err := json.Unmarshal([]byte(s), &blob); err != nil {
			return nil
		}
		var out []cardMP4
		for _, me := range blob.MediaEntities {
			best := ""
			bestRate := -1
			for _, v := range me.VideoInfo.Variants {
				if v.ContentType == "video/mp4" && v.Bitrate > bestRate {
					bestRate = v.Bitrate
					best = v.URL
				}
			}
			if best != "" {
				out = append(out, cardMP4{MediaID: me.IDStr, URL: best})
			}
		}
		return out
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil
	}
	if strings.HasSuffix(u.Path, ".mp4") {
		return []cardMP4{{URL: s}}
	}
	return nil
}

// summarizeSourceResult reports where video-like payloads hide in a source
// result that parseTweet found media-less: top-level keys, card template and
// binding keys, entities urls, extended_entities presence.
func summarizeSourceResult(raw json.RawMessage) string {
	var res struct {
		Typename string `json:"__typename"`
		Legacy   struct {
			ExtendedEntities *struct {
				Media []struct {
					Type string `json:"type"`
				} `json:"media"`
			} `json:"extended_entities"`
			Entities *struct {
				Urls []struct {
					ExpandedURL string `json:"expanded_url"`
				} `json:"urls"`
			} `json:"entities"`
		} `json:"legacy"`
		Card struct {
			Legacy struct {
				Name           string `json:"name"`
				BindingValues []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"string_value"`
						Card        *struct {
							Legacy struct {
								Name string `json:"name"`
							} `json:"legacy"`
						} `json:"card"`
					} `json:"value"`
				} `json:"binding_values"`
			} `json:"legacy"`
		} `json:"card"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "unparseable"
	}
	parts := []string{}
	if res.Legacy.ExtendedEntities != nil {
		types := []string{}
		for _, m := range res.Legacy.ExtendedEntities.Media {
			types = append(types, m.Type)
		}
		parts = append(parts, "ext_media=["+strings.Join(types, ",")+"]")
	}
	if res.Legacy.Entities != nil {
		urls := []string{}
		for _, u := range res.Legacy.Entities.Urls {
			urls = append(urls, u.ExpandedURL)
		}
		parts = append(parts, "urls=["+strings.Join(urls, " ")+"]")
	}
	if res.Card.Legacy.Name != "" {
		binds := []string{}
		for _, b := range res.Card.Legacy.BindingValues {
			v := b.Value.StringValue
			if v == "" && b.Value.Card != nil {
				v = "nested:" + b.Value.Card.Legacy.Name
			}
			if len(v) > 80 {
				v = v[:80] + "…"
			}
			binds = append(binds, b.Key+"="+v)
		}
		parts = append(parts, "card="+res.Card.Legacy.Name+" binds=["+strings.Join(binds, " ")+"]")
	}
	if len(parts) == 0 {
		return "typename=" + res.Typename + " (no ext_entities, no urls, no card)"
	}
	return "typename=" + res.Typename + " " + strings.Join(parts, " ")
}
