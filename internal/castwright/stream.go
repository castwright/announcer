package castwright

import (
	"encoding/json"
	"net/url"
	"strconv"
)

// Stream is what announcer knows of the engine's stream: whether it's live
// and since when, the stream type, and the title and category. Announcer
// only reads these. The engine owns the title, category and tags (plugin API
// §12).
type Stream struct {
	NoState bool `json:"no_state,omitempty"` // not granted state:read: nothing is known

	Live  bool  `json:"live"`
	Since int64 `json:"since_unix,omitempty"` // when this go-live started

	StreamType     string `json:"stream_type,omitempty"`      // the active type's id
	StreamTypeName string `json:"stream_type_name,omitempty"` // and its name

	Title     string `json:"title,omitempty"`
	Game      string `json:"game,omitempty"`
	YouTubeID string `json:"youtube_id,omitempty"` // the broadcast this go-live uses
	InfoError string `json:"info_error,omitempty"`
}

// Vars are the template variables the stream gives, only those it knows:
// {title}, {game}, {stream_type}, {youtube_id} and {youtube_url}.
func (s Stream) Vars() map[string]string {
	v := map[string]string{}
	set := func(k, val string) {
		if val != "" {
			v[k] = val
		}
	}
	set("title", s.Title)
	set("game", s.Game)
	if s.StreamTypeName != "" {
		set("stream_type", s.StreamTypeName)
	} else {
		set("stream_type", s.StreamType)
	}
	if s.YouTubeID != "" {
		set("youtube_id", s.YouTubeID)
		set("youtube_url", "https://www.youtube.com/watch?v="+url.QueryEscape(s.YouTubeID))
	}
	return v
}

// applyLive reads live.get's answer (or the live event's data):
// {live, since_unix, youtube: [{output, broadcast: {id, …}, state}]}.
func (s *Stream) applyLive(raw json.RawMessage) {
	var d struct {
		Live    bool            `json:"live"`
		Since   json.Number     `json:"since_unix"`
		YouTube json.RawMessage `json:"youtube"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return
	}
	s.Live = d.Live
	if n, err := strconv.ParseInt(d.Since.String(), 10, 64); err == nil && d.Live {
		s.Since = n
	}
	var yt []struct {
		Broadcast *struct {
			ID string `json:"id"`
		} `json:"broadcast"`
	}
	if json.Unmarshal(d.YouTube, &yt) == nil {
		for _, y := range yt {
			if y.Broadcast != nil && y.Broadcast.ID != "" {
				s.YouTubeID = y.Broadcast.ID
				break
			}
		}
	}
}

// applyType reads stream-type.get's answer: {active, types: [{id, name}]}.
func (s *Stream) applyType(raw json.RawMessage) {
	var d struct {
		Active *string `json:"active"`
		Types  []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"types"`
	}
	if json.Unmarshal(raw, &d) != nil || d.Active == nil {
		return
	}
	s.StreamType = *d.Active
	for _, t := range d.Types {
		if t.ID == *d.Active {
			s.StreamTypeName = t.Name
		}
	}
}

// applyInfo reads stream-info.get's answer: {twitch: {title, category} or
// {error}, youtube: {title, …} or {error}}. Twitch's title wins; YouTube's
// fills in when Twitch has none.
func (s *Stream) applyInfo(raw json.RawMessage) {
	type info struct {
		Title    string `json:"title"`
		Category string `json:"category"`
		Error    string `json:"error"`
	}
	var d struct {
		Twitch  *info `json:"twitch"`
		YouTube *info `json:"youtube"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return
	}
	for _, i := range []*info{d.Twitch, d.YouTube} {
		if i == nil {
			continue
		}
		if i.Error != "" && s.InfoError == "" {
			s.InfoError = i.Error
		}
		if s.Title == "" {
			s.Title = i.Title
		}
		if s.Game == "" {
			s.Game = i.Category
		}
	}
}
