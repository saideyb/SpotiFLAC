package backend

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	id3v2 "github.com/bogem/id3v2/v2"
)

const (
	scAPIBase     = "https://api-v2.soundcloud.com"
	scHomePage    = "https://soundcloud.com/"
	scUserAgent   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	scClientIDTTL = 6 * time.Hour
)

// SCTrack is a normalized SoundCloud track suitable for download + UI display.
type SCTrack struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	Artist        string `json:"artist"`
	Permalink     string `json:"permalink"`
	ArtworkURL    string `json:"artwork_url"`
	DurationMs    int64  `json:"duration_ms"`
	Genre         string `json:"genre"`
	TagList       string `json:"tag_list"`
	Description   string `json:"description"`
	ReleaseDate   string `json:"release_date"`
	Streamable    bool   `json:"streamable"`
	transcodings  []scTranscoding
}

type SCPlaylist struct {
	ID          int64     `json:"id"`
	Title       string    `json:"title"`
	Creator     string    `json:"creator"`
	ArtworkURL  string    `json:"artwork_url"`
	Permalink   string    `json:"permalink"`
	Description string    `json:"description"`
	Tracks      []SCTrack `json:"tracks"`
	TrackCount  int       `json:"track_count"`
}

type SCResolveResult struct {
	Kind     string      `json:"kind"`
	Track    *SCTrack    `json:"track,omitempty"`
	Playlist *SCPlaylist `json:"playlist,omitempty"`
}

type scTranscoding struct {
	URL      string
	Preset   string
	Protocol string // "hls" or "progressive"
	MimeType string
	Quality  string
}

type scResolveRaw struct {
	Kind         string           `json:"kind"`
	ID           int64            `json:"id"`
	Title        string           `json:"title"`
	Permalink    string           `json:"permalink"`
	PermalinkURL string           `json:"permalink_url"`
	ArtworkURL   string           `json:"artwork_url"`
	Description  string           `json:"description"`
	Duration     int64            `json:"duration"`
	Genre        string           `json:"genre"`
	TagList      string           `json:"tag_list"`
	Streamable   bool             `json:"streamable"`
	DisplayDate  string           `json:"display_date"`
	ReleaseDate  string           `json:"release_date"`
	CreatedAt    string           `json:"created_at"`
	User         scUserRaw        `json:"user"`
	Media        scMediaRaw       `json:"media"`
	Tracks       []scResolveRaw   `json:"tracks"`
	TrackCount   int              `json:"track_count"`
	PublisherMD  *scPublisherRaw  `json:"publisher_metadata,omitempty"`
}

type scUserRaw struct {
	ID         int64  `json:"id"`
	Username   string `json:"username"`
	Permalink  string `json:"permalink"`
	AvatarURL  string `json:"avatar_url"`
}

type scPublisherRaw struct {
	Artist        string `json:"artist"`
	AlbumTitle    string `json:"album_title"`
	ReleaseTitle  string `json:"release_title"`
	Publisher     string `json:"publisher"`
	ISRC          string `json:"isrc"`
	UPCorEAN      string `json:"upc_or_ean"`
}

type scMediaRaw struct {
	Transcodings []scTranscodingRaw `json:"transcodings"`
}

type scTranscodingRaw struct {
	URL      string `json:"url"`
	Preset   string `json:"preset"`
	Duration int64  `json:"duration"`
	Snipped  bool   `json:"snipped"`
	Format   struct {
		Protocol string `json:"protocol"`
		MimeType string `json:"mime_type"`
	} `json:"format"`
	Quality string `json:"quality"`
}

// SoundCloudClient handles all SoundCloud HTTP work + client_id rotation.
type SoundCloudClient struct {
	httpClient *http.Client

	mu          sync.RWMutex
	clientID    string
	clientIDExp time.Time
}

func NewSoundCloudClient() *SoundCloudClient {
	return &SoundCloudClient{
		httpClient: &http.Client{Timeout: 60 * time.Second},
	}
}

// Resolve returns either a track or a playlist for the given soundcloud.com URL.
func (c *SoundCloudClient) Resolve(scURL string) (*SCResolveResult, error) {
	scURL = strings.TrimSpace(scURL)
	if scURL == "" {
		return nil, errors.New("soundcloud: empty url")
	}
	if !strings.Contains(scURL, "soundcloud.com") {
		return nil, errors.New("soundcloud: not a soundcloud.com url")
	}

	cid, err := c.getClientID()
	if err != nil {
		return nil, fmt.Errorf("soundcloud: client_id: %w", err)
	}

	q := url.Values{}
	q.Set("url", scURL)
	q.Set("client_id", cid)

	body, err := c.apiGet("/resolve", q)
	if err != nil {
		return nil, fmt.Errorf("soundcloud: resolve: %w", err)
	}

	var raw scResolveRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("soundcloud: parse resolve: %w", err)
	}

	switch raw.Kind {
	case "track":
		t := scTrackFromRaw(raw)
		return &SCResolveResult{Kind: "track", Track: &t}, nil
	case "playlist", "system-playlist":
		p, err := c.expandPlaylist(raw, cid)
		if err != nil {
			return nil, err
		}
		return &SCResolveResult{Kind: "playlist", Playlist: p}, nil
	default:
		return nil, fmt.Errorf("soundcloud: unsupported url kind %q (only tracks and playlists)", raw.Kind)
	}
}

// DownloadTrack writes the track audio to outputDir and returns the resulting file path.
// progressCB receives (bytesDownloaded, totalBytesOrZero). totalBytesOrZero is 0 when unknown (HLS).
func (c *SoundCloudClient) DownloadTrack(track *SCTrack, outputDir string, progressCB func(downloaded, total int64)) (string, error) {
	if track == nil {
		return "", errors.New("soundcloud: nil track")
	}
	if !track.Streamable {
		return "", errors.New("soundcloud: track is not streamable")
	}
	if len(track.transcodings) == 0 {
		return "", errors.New("soundcloud: no transcodings available")
	}

	cid, err := c.getClientID()
	if err != nil {
		return "", err
	}

	transcoding, ext := pickBestTranscoding(track.transcodings)
	if transcoding.URL == "" {
		return "", errors.New("soundcloud: no usable transcoding found")
	}

	streamURL, err := c.resolveStreamURL(transcoding.URL, cid)
	if err != nil {
		return "", fmt.Errorf("soundcloud: resolve stream url: %w", err)
	}

	if outputDir == "" {
		outputDir = "."
	}
	if outputDir != "." {
		if err := os.MkdirAll(outputDir, 0o755); err != nil {
			return "", fmt.Errorf("soundcloud: mkdir: %w", err)
		}
	}

	filename := sanitizeFilename(fmt.Sprintf("%s - %s", firstNonEmpty(track.Artist, "Unknown Artist"), firstNonEmpty(track.Title, "Untitled"))) + "." + ext
	outputPath := filepath.Join(outputDir, filename)
	resolvedPath, alreadyExists := ResolveOutputPathForDownload(outputPath, GetRedownloadWithSuffixSetting())
	if alreadyExists {
		return resolvedPath, nil
	}

	tempPath := resolvedPath + ".part"
	defer os.Remove(tempPath)

	switch transcoding.Protocol {
	case "hls":
		if err := c.downloadHLS(streamURL, tempPath, ext, progressCB); err != nil {
			return "", fmt.Errorf("soundcloud: hls download: %w", err)
		}
	case "progressive":
		if err := c.downloadProgressive(streamURL, tempPath, progressCB); err != nil {
			return "", fmt.Errorf("soundcloud: progressive download: %w", err)
		}
	default:
		return "", fmt.Errorf("soundcloud: unsupported protocol %q", transcoding.Protocol)
	}

	coverBytes, coverMIME, _ := c.downloadCoverArt(track.ArtworkURL)
	if ext == "mp3" {
		if err := embedMP3Metadata(tempPath, track, coverBytes, coverMIME); err != nil {
			fmt.Printf("[SoundCloud] metadata embed warning: %v\n", err)
		}
	}

	if err := os.Rename(tempPath, resolvedPath); err != nil {
		return "", fmt.Errorf("soundcloud: finalize: %w", err)
	}
	return resolvedPath, nil
}

// === client_id discovery ===

func (c *SoundCloudClient) getClientID() (string, error) {
	if override := strings.TrimSpace(GetSoundCloudClientIDSetting()); override != "" {
		return override, nil
	}

	c.mu.RLock()
	if c.clientID != "" && time.Now().Before(c.clientIDExp) {
		cid := c.clientID
		c.mu.RUnlock()
		return cid, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clientID != "" && time.Now().Before(c.clientIDExp) {
		return c.clientID, nil
	}

	cid, err := c.scrapeClientID()
	if err != nil {
		return "", err
	}
	c.clientID = cid
	c.clientIDExp = time.Now().Add(scClientIDTTL)
	return cid, nil
}

var scScriptSrcRe = regexp.MustCompile(`<script[^>]+src="([^"]+\.js[^"]*)"`)
var scClientIDRe = regexp.MustCompile(`client_id\s*[:=]\s*"([a-zA-Z0-9]{32})"`)

func (c *SoundCloudClient) scrapeClientID() (string, error) {
	html, err := c.fetchString(scHomePage)
	if err != nil {
		return "", fmt.Errorf("fetch homepage: %w", err)
	}
	matches := scScriptSrcRe.FindAllStringSubmatch(html, -1)
	if len(matches) == 0 {
		return "", errors.New("no script tags found on soundcloud.com")
	}

	for i := len(matches) - 1; i >= 0; i-- {
		src := matches[i][1]
		if !strings.HasPrefix(src, "http") {
			continue
		}
		js, err := c.fetchString(src)
		if err != nil {
			continue
		}
		if m := scClientIDRe.FindStringSubmatch(js); len(m) == 2 {
			return m[1], nil
		}
	}
	return "", errors.New("client_id not found in any script bundle")
}

func (c *SoundCloudClient) fetchString(rawURL string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", scUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// === api helpers ===

func (c *SoundCloudClient) apiGet(path string, query url.Values) ([]byte, error) {
	full := scAPIBase + path
	if query != nil {
		full += "?" + query.Encode()
	}
	req, err := http.NewRequest(http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", scUserAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return body, nil
}

func (c *SoundCloudClient) resolveStreamURL(transcodingURL, clientID string) (string, error) {
	u, err := url.Parse(transcodingURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", scUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}

	var wrap struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		return "", err
	}
	if wrap.URL == "" {
		return "", errors.New("empty stream url")
	}
	return wrap.URL, nil
}

// === playlist expansion ===

func (c *SoundCloudClient) expandPlaylist(raw scResolveRaw, clientID string) (*SCPlaylist, error) {
	playlist := &SCPlaylist{
		ID:          raw.ID,
		Title:       raw.Title,
		Creator:     raw.User.Username,
		ArtworkURL:  upgradeArtworkURL(raw.ArtworkURL),
		Permalink:   raw.PermalinkURL,
		Description: raw.Description,
		TrackCount:  raw.TrackCount,
	}

	stubIDs := make([]string, 0, len(raw.Tracks))
	hydratedByID := make(map[int64]scResolveRaw, len(raw.Tracks))
	order := make([]int64, 0, len(raw.Tracks))

	for _, t := range raw.Tracks {
		order = append(order, t.ID)
		if len(t.Media.Transcodings) > 0 || t.Title != "" {
			hydratedByID[t.ID] = t
		} else {
			stubIDs = append(stubIDs, strconv.FormatInt(t.ID, 10))
		}
	}

	for len(stubIDs) > 0 {
		batch := stubIDs
		if len(batch) > 50 {
			batch = stubIDs[:50]
			stubIDs = stubIDs[50:]
		} else {
			stubIDs = nil
		}
		q := url.Values{}
		q.Set("ids", strings.Join(batch, ","))
		q.Set("client_id", clientID)
		body, err := c.apiGet("/tracks", q)
		if err != nil {
			return nil, fmt.Errorf("hydrate playlist tracks: %w", err)
		}
		var hydrated []scResolveRaw
		if err := json.Unmarshal(body, &hydrated); err != nil {
			return nil, fmt.Errorf("parse hydrated tracks: %w", err)
		}
		for _, t := range hydrated {
			hydratedByID[t.ID] = t
		}
	}

	for _, id := range order {
		if t, ok := hydratedByID[id]; ok {
			playlist.Tracks = append(playlist.Tracks, scTrackFromRaw(t))
		}
	}
	return playlist, nil
}

func scTrackFromRaw(raw scResolveRaw) SCTrack {
	artist := raw.User.Username
	if raw.PublisherMD != nil && strings.TrimSpace(raw.PublisherMD.Artist) != "" {
		artist = raw.PublisherMD.Artist
	}
	releaseDate := firstNonEmpty(raw.ReleaseDate, raw.DisplayDate, raw.CreatedAt)
	if len(releaseDate) > 10 {
		releaseDate = releaseDate[:10]
	}

	transcodings := make([]scTranscoding, 0, len(raw.Media.Transcodings))
	for _, t := range raw.Media.Transcodings {
		if t.Snipped {
			continue
		}
		transcodings = append(transcodings, scTranscoding{
			URL:      t.URL,
			Preset:   t.Preset,
			Protocol: t.Format.Protocol,
			MimeType: t.Format.MimeType,
			Quality:  t.Quality,
		})
	}

	return SCTrack{
		ID:           raw.ID,
		Title:        raw.Title,
		Artist:       artist,
		Permalink:    raw.PermalinkURL,
		ArtworkURL:   upgradeArtworkURL(raw.ArtworkURL),
		DurationMs:   raw.Duration,
		Genre:        raw.Genre,
		TagList:      raw.TagList,
		Description:  raw.Description,
		ReleaseDate:  releaseDate,
		Streamable:   raw.Streamable && len(transcodings) > 0,
		transcodings: transcodings,
	}
}

// pickBestTranscoding prefers progressive MP3 (simplest, fastest) then HLS MP3 then HLS Opus.
// Returns the chosen transcoding plus the file extension to use.
func pickBestTranscoding(ts []scTranscoding) (scTranscoding, string) {
	type candidate struct {
		t   scTranscoding
		ext string
		rank int
	}
	var best *candidate
	for _, t := range ts {
		mt := strings.ToLower(t.MimeType)
		var ext string
		var rank int
		switch {
		case t.Protocol == "progressive" && strings.Contains(mt, "mpeg"):
			ext, rank = "mp3", 100
		case t.Protocol == "hls" && strings.Contains(mt, "mpeg"):
			ext, rank = "mp3", 80
		case t.Protocol == "hls" && strings.Contains(mt, "mp4"):
			ext, rank = "m4a", 60
		case t.Protocol == "hls" && (strings.Contains(mt, "opus") || strings.Contains(mt, "ogg")):
			ext, rank = "opus", 40
		case t.Protocol == "progressive":
			ext, rank = "mp3", 50
		default:
			continue
		}
		if strings.EqualFold(t.Quality, "hq") {
			rank += 5
		}
		c := candidate{t: t, ext: ext, rank: rank}
		if best == nil || c.rank > best.rank {
			best = &c
		}
	}
	if best == nil {
		return scTranscoding{}, ""
	}
	return best.t, best.ext
}

// === downloads ===

func (c *SoundCloudClient) downloadProgressive(streamURL, outputPath string, progressCB func(int64, int64)) error {
	req, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", scUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("http %d", resp.StatusCode)
	}

	out, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer out.Close()

	total := resp.ContentLength
	var written int64
	buf := make([]byte, 64*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			written += int64(n)
			if progressCB != nil {
				progressCB(written, total)
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

func (c *SoundCloudClient) downloadHLS(playlistURL, outputPath, ext string, progressCB func(int64, int64)) error {
	playlistText, err := c.fetchString(playlistURL)
	if err != nil {
		return fmt.Errorf("fetch m3u8: %w", err)
	}
	segments := parseM3U8Segments(playlistText, playlistURL)
	if len(segments) == 0 {
		return errors.New("no segments in m3u8")
	}

	tmpDir, err := os.MkdirTemp("", "spotiflac-sc-hls-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	concatList := filepath.Join(tmpDir, "concat.txt")
	listFile, err := os.Create(concatList)
	if err != nil {
		return err
	}

	var written int64
	for i, segURL := range segments {
		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%05d", i))
		n, err := c.downloadSegment(segURL, segPath)
		if err != nil {
			listFile.Close()
			return fmt.Errorf("segment %d: %w", i, err)
		}
		written += n
		if _, werr := fmt.Fprintf(listFile, "file '%s'\n", strings.ReplaceAll(segPath, "'", `'\''`)); werr != nil {
			listFile.Close()
			return werr
		}
		if progressCB != nil {
			progressCB(written, 0)
		}
	}
	if err := listFile.Close(); err != nil {
		return err
	}

	ffmpegPath, err := GetFFmpegPath()
	if err != nil {
		return fmt.Errorf("ffmpeg required: %w", err)
	}

	args := []string{"-y", "-f", "concat", "-safe", "0", "-i", concatList}
	switch ext {
	case "mp3", "m4a", "opus":
		args = append(args, "-c", "copy")
	default:
		args = append(args, "-c", "copy")
	}
	args = append(args, outputPath)

	cmd := exec.Command(ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, truncate(stderr.String(), 400))
	}
	return nil
}

func (c *SoundCloudClient) downloadSegment(segURL, outputPath string) (int64, error) {
	req, err := http.NewRequest(http.MethodGet, segURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", scUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("http %d", resp.StatusCode)
	}
	out, err := os.Create(outputPath)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	return io.Copy(out, resp.Body)
}

func parseM3U8Segments(playlist, baseURL string) []string {
	base, _ := url.Parse(baseURL)
	var segments []string
	scanner := bufio.NewScanner(strings.NewReader(playlist))
	scanner.Buffer(make([]byte, 256*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if base != nil {
			if ref, err := url.Parse(line); err == nil {
				segments = append(segments, base.ResolveReference(ref).String())
				continue
			}
		}
		segments = append(segments, line)
	}
	return segments
}

// === cover art ===

func (c *SoundCloudClient) downloadCoverArt(artworkURL string) ([]byte, string, error) {
	if artworkURL == "" {
		return nil, "", nil
	}
	req, err := http.NewRequest(http.MethodGet, artworkURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", scUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, "", err
	}
	mime := resp.Header.Get("Content-Type")
	if mime == "" {
		mime = "image/jpeg"
	}
	return body, mime, nil
}

func upgradeArtworkURL(raw string) string {
	if raw == "" {
		return ""
	}
	for _, sz := range []string{"-large", "-t300x300", "-t500x500", "-small", "-tiny", "-mini", "-badge", "-crop"} {
		if strings.Contains(raw, sz) {
			return strings.Replace(raw, sz, "-t500x500", 1)
		}
	}
	return raw
}

// === metadata embed ===

func embedMP3Metadata(filePath string, track *SCTrack, coverData []byte, coverMIME string) error {
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: false})
	if err != nil {
		return err
	}
	defer tag.Close()

	tag.SetDefaultEncoding(id3v2.EncodingUTF8)
	tag.SetTitle(track.Title)
	tag.SetArtist(track.Artist)
	if track.Genre != "" {
		tag.SetGenre(track.Genre)
	}
	if track.ReleaseDate != "" {
		if len(track.ReleaseDate) >= 4 {
			tag.SetYear(track.ReleaseDate[:4])
		}
	}
	if track.Permalink != "" {
		tag.AddCommentFrame(id3v2.CommentFrame{
			Encoding: id3v2.EncodingUTF8,
			Language: "eng",
			Text:     track.Permalink,
		})
	}

	if len(coverData) > 0 {
		tag.AddAttachedPicture(id3v2.PictureFrame{
			Encoding:    id3v2.EncodingUTF8,
			MimeType:    coverMIME,
			PictureType: id3v2.PTFrontCover,
			Description: "Cover",
			Picture:     coverData,
		})
	}

	return tag.Save()
}

// === small utils ===

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
