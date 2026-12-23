package agentwechat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"  // For reading sizes.
	_ "image/jpeg" // For reading sizes.
	_ "image/png"  // For reading sizes.
	"net/http"
	"os"
	"strings"
	"time"

	"go.mau.fi/util/ffmpeg"
	_ "golang.org/x/image/webp" // For reading sizes.

	"github.com/errordlien/honeycomb-wechat/pkg/wechat"
)

const (
	downloadTimeout = 10 * time.Minute
	maxDownload     = 512 << 20
)

type mediaAsset struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Variant     string `json:"variant"`
	ContentType string `json:"contentType"`
	Filename    string `json:"filename"`
	Preview     *struct {
		ContentType string `json:"contentType"`
	} `json:"preview"`
}

// rank orders the copies of a file from best to worst. 0 is not wanted.
func (a *mediaAsset) rank() int {
	switch a.Variant {
	case "original":
		return 5
	case "standard", "normal":
		return 4
	case "best", "":
		return 3
	case "encoded":
		return 2
	}
	return 0
}

type mediaJob struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	AssetID string `json:"assetId"`
	Reason  string `json:"reason"`
}

func (c *client) Download(ctx context.Context, msg *wechat.Message) (*wechat.File, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	ref := msg.Ref
	if ref == "" {
		var err error
		if ref, err = c.findRef(ctx, msg.ChatID, msg.ID); err != nil {
			return nil, err
		}
	}
	asset, better, err := c.available(ctx, ref)
	if err != nil {
		return nil, err
	}
	if asset == nil || better {
		fetched, err := c.fetch(ctx, ref)
		if err == nil {
			asset = fetched
		} else if asset == nil {
			return nil, err
		}
	}
	return c.read(ctx, msg, asset)
}

// available returns the best copy the daemon already has, or nil. better is
// true if WeChat may still have a better one.
func (c *client) available(ctx context.Context, ref string) (best *mediaAsset, better bool, err error) {
	var page struct {
		Items []*mediaAsset `json:"items"`
	}
	if err = c.get(ctx, &page, nil, "messages", ref, "media"); err != nil {
		return nil, false, err
	}
	for _, a := range page.Items {
		if a.State == "available" && a.rank() > 0 && (best == nil || a.rank() > best.rank()) {
			best = a
		}
	}
	for _, a := range page.Items {
		better = better || (best != nil && a.State == "pending" && a.rank() > best.rank())
	}
	return best, better, nil
}

// fetch downloads the file from WeChat.
func (c *client) fetch(ctx context.Context, ref string) (*mediaAsset, error) {
	var job mediaJob
	err := c.post(ctx, &job, "", map[string]string{"messageId": ref, "quality": "best"}, "messages", ref, "media-transfers")
	if err != nil {
		return nil, err
	}
	id := job.ID
	for job.State == "queued" || job.State == "running" {
		if err = wait(ctx, pollInterval); err != nil {
			return nil, err
		}
		job = mediaJob{}
		if err = c.get(ctx, &job, nil, "media-jobs", id); err != nil {
			return nil, err
		}
	}
	switch job.State {
	case "available", "completed", "succeeded":
	case "expired":
		return nil, wechat.ErrMediaGone
	default:
		return nil, fmt.Errorf("WeChat's download ended as %s: %s", job.State, job.Reason)
	}
	if job.AssetID != "" {
		asset := new(mediaAsset)
		if err = c.get(ctx, asset, nil, "media", job.AssetID); err != nil {
			return nil, err
		}
		return asset, nil
	}
	asset, _, err := c.available(ctx, ref)
	if err == nil && asset == nil {
		err = errors.New("agent-wechat downloaded the file but doesn't have it")
	}
	return asset, err
}

func (c *client) read(ctx context.Context, msg *wechat.Message, asset *mediaAsset) (*wechat.File, error) {
	p, err := c.path(ctx, "media", asset.ID, "content")
	if err != nil {
		return nil, err
	}
	query := map[string][]string{}
	isPicture := msg.Kind == wechat.KindImage || msg.Kind == wechat.KindSticker
	// WeChat has picture formats of its own. The preview is one everybody has.
	if isPicture && !webPicture(asset.ContentType) && asset.Preview != nil {
		query["representation"] = []string{"preview"}
	}
	data, header, err := c.api.bytes(ctx, p, query, maxDownload)
	if err != nil {
		return nil, err
	}
	file := &wechat.File{Data: data, MIME: first(header.Get("Content-Type"), asset.ContentType)}
	if file.MIME == "" || file.MIME == "application/octet-stream" {
		file.MIME = http.DetectContentType(data)
	}
	if msg.FileName == "" && msg.Kind == wechat.KindFile {
		msg.FileName = first(asset.Filename, msg.Text)
	}
	switch msg.Kind {
	case wechat.KindImage, wechat.KindSticker:
		if size, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			file.Width, file.Height = size.Width, size.Height
		}
	case wechat.KindVoice:
		c.toOgg(ctx, file)
		c.probe(ctx, file)
	case wechat.KindVideo:
		c.probe(ctx, file)
	}
	return file, nil
}

func webPicture(mime string) bool {
	switch mime {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	}
	return false
}

// toOgg makes a voice message what Matrix apps expect. If it can't, the
// original is better than nothing.
func (c *client) toOgg(ctx context.Context, file *wechat.File) {
	if strings.HasPrefix(file.MIME, "audio/ogg") || !ffmpeg.Supported() {
		return
	}
	out, err := ffmpeg.ConvertBytes(ctx, file.Data, ".ogg", nil, []string{"-c:a", "libopus", "-b:a", "32k"}, file.MIME)
	if err != nil {
		c.log.Warn().Err(err).Str("mime", file.MIME).Msg("Failed to convert a WeChat voice message")
		return
	}
	file.Data, file.MIME = out, "audio/ogg"
}

// probe fills in the length and size of a recording.
func (c *client) probe(ctx context.Context, file *wechat.File) {
	if !ffmpeg.ProbeSupported() {
		return
	}
	tmp, err := os.CreateTemp("", "wechat-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(file.Data)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return
	}
	result, err := ffmpeg.Probe(ctx, tmp.Name())
	if err != nil {
		c.log.Debug().Err(err).Msg("Failed to measure WeChat media")
		return
	}
	if result.Format != nil {
		file.Duration = time.Duration(result.Format.Duration * float64(time.Second))
	}
	for _, stream := range result.Streams {
		if stream.Width > 0 {
			file.Width, file.Height = stream.Width, stream.Height
		}
	}
}
