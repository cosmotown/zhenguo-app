package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	openhongguo "github.com/beilunyang/openhongguo/sdk"
	sdkmodel "github.com/beilunyang/openhongguo/sdk/model"
)

const (
	hongguoSDKPlaybackPath  = "/novel/player/multi_video_model/player/v1"
	hongguoSDKVideoTabPath  = "/reading/bookapi/video_tab/multi_video_model/v1/"
	hongguoSDKSinglePath    = "/novel/player/video_model/v1/"
	hongguoSDKV5Label       = "V5"
	hongguoSDKVideoTabLabel = "video_tab"
	hongguoSDKSingleLabel   = "SDK 单集取流"
	hongguoSDKRegisterLabel = "游客注册"
)

type hongguoSDKPlaybackTraceKey struct{}

type hongguoSDKPlaybackTrace struct {
	episodeID    string
	endpoint     string
	host         string
	status       int
	network      error
	failure      *hongguoPlaybackFailure
	lastEmpty    *hongguoPlaybackFailure
	lastV5       *hongguoPlaybackFailure
	lastVideoTab *hongguoPlaybackFailure
}

func (trace *hongguoSDKPlaybackTrace) begin(address *url.URL) {
	switch address.Path {
	case hongguoSDKPlaybackPath:
		trace.endpoint = hongguoSDKV5Label
		trace.lastV5, trace.lastVideoTab = nil, nil
	case hongguoSDKVideoTabPath:
		trace.endpoint = hongguoSDKVideoTabLabel
	case hongguoSDKSinglePath:
		trace.endpoint = hongguoSDKSingleLabel
	default:
		trace.endpoint = hongguoSDKRegisterLabel
	}
	trace.host = address.Hostname()
	trace.status, trace.network, trace.failure = 0, nil, nil
}

func (trace *hongguoSDKPlaybackTrace) inspect(body []byte, encoding string) {
	if trace.endpoint == hongguoSDKRegisterLabel || trace.status != http.StatusOK {
		return
	}
	if strings.EqualFold(encoding, "gzip") {
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			trace.failure = trace.result(hongguoPlaybackFormat)
			return
		}
		defer reader.Close()
		body, err = io.ReadAll(io.LimitReader(reader, hongguoSDKMaxResponseBytes+1))
		if err != nil || len(body) > hongguoSDKMaxResponseBytes {
			trace.failure = trace.result(hongguoPlaybackFormat)
			return
		}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		trace.lastEmpty = trace.result(hongguoPlaybackEmpty)
		if trace.endpoint == hongguoSDKV5Label {
			trace.lastV5 = trace.lastEmpty
		} else if trace.endpoint == hongguoSDKVideoTabLabel {
			trace.lastVideoTab = trace.lastEmpty
		}
		return
	}
	envelope := decodeHongguoPlaybackObject(body)
	if envelope == nil {
		trace.failure = trace.result(hongguoPlaybackFormat)
		return
	}
	if code := hongguoPlaybackBusinessCode(envelope); code != "" {
		trace.failure = hongguoPlaybackBusinessFailure(code)
		trace.failure.endpoint, trace.failure.host = trace.endpoint, trace.host
		return
	}
	data := nestedMap(envelope, "data")
	if _, grouped := data["1004"]; grouped {
		data = nestedMap(data, "1004")
	} else if _, grouped := data["video_model_data"]; grouped {
		data = nestedMap(data, "video_model_data")
	}
	entry := data
	if _, direct := data["video_model"]; !direct {
		entry = nestedMap(data, trace.episodeID)
	}
	for _, id := range []string{mapString(entry, "episode_id"), mapString(entry, "vid")} {
		if id != "" && id != trace.episodeID {
			trace.failure = trace.result(hongguoPlaybackModelMissing)
			return
		}
	}
	switch model := entry["video_model"].(type) {
	case nil, map[string]any:
	case string:
		if decodeHongguoPlaybackObject([]byte(model)) == nil {
			trace.failure = trace.result(hongguoPlaybackFormat)
		}
	default:
		trace.failure = trace.result(hongguoPlaybackFormat)
	}
}

func (trace *hongguoSDKPlaybackTrace) result(kind string) *hongguoPlaybackFailure {
	return &hongguoPlaybackFailure{kind: kind, endpoint: trace.endpoint, host: trace.host, status: trace.status}
}

func (trace *hongguoSDKPlaybackTrace) sdkError(err error) error {
	failure := trace.classify(err)
	var previous []string
	for _, route := range []*hongguoPlaybackFailure{trace.lastV5, trace.lastVideoTab} {
		if route != nil && route.endpoint != failure.endpoint {
			previous = append(previous, route.Error())
		}
	}
	if len(previous) == 0 {
		return failure
	}
	return fmt.Errorf("%w（此前 %s）", failure, strings.Join(previous, "，"))
}

func (trace *hongguoSDKPlaybackTrace) classify(err error) *hongguoPlaybackFailure {
	if status := trace.status; status != 0 && status != http.StatusOK {
		if errors.Is(err, openhongguo.ErrAnonymousLimited) && trace.lastEmpty != nil &&
			(status == http.StatusNotFound || status == http.StatusMethodNotAllowed) && trace.endpoint != hongguoSDKRegisterLabel {
			return trace.lastEmpty
		}
		failure := hongguoPlaybackHTTPFailure(status, trace.endpoint)
		failure.host = trace.host
		if trace.endpoint == hongguoSDKRegisterLabel && failure.kind == hongguoPlaybackUnavailable {
			failure.kind = hongguoPlaybackHTTP
		}
		return failure
	}
	var business *openhongguo.CodeError
	var syntax *json.SyntaxError
	var jsonType *json.UnmarshalTypeError
	switch {
	case trace.network != nil:
		failure := trace.result(hongguoPlaybackNetwork)
		failure.cause = trace.network
		return failure
	case trace.failure != nil && trace.failure.kind != hongguoPlaybackBusiness:
		return trace.failure
	case errors.As(err, &business):
		failure := trace.failure
		if failure == nil {
			failure = trace.result(hongguoPlaybackBusiness)
		}
		switch {
		case errors.Is(err, openhongguo.ErrAuthenticationRequired):
			failure.kind = hongguoPlaybackAuth
		case errors.Is(err, openhongguo.ErrChallengeRequired):
			failure.kind = hongguoPlaybackVerify
		case errors.Is(err, openhongguo.ErrDeviceRejected):
			failure.kind = hongguoPlaybackDeviceRejected
		case errors.Is(err, openhongguo.ErrRateLimited):
			failure.kind = hongguoPlaybackRate
		case errors.Is(err, openhongguo.ErrContentUnavailable):
			failure.kind = hongguoPlaybackContent
		}
		return failure
	case trace.failure != nil:
		return trace.failure
	case errors.Is(err, openhongguo.ErrAnonymousLimited):
		if trace.endpoint != hongguoSDKRegisterLabel && trace.lastEmpty != nil {
			return trace.lastEmpty
		}
		return trace.result(hongguoPlaybackAuth)
	case errors.Is(err, openhongguo.ErrAuthenticationRequired):
		return trace.result(hongguoPlaybackAuth)
	case errors.Is(err, openhongguo.ErrSignatureRejected):
		return trace.result(hongguoPlaybackDenied)
	case errors.Is(err, openhongguo.ErrRateLimited):
		return trace.result(hongguoPlaybackRate)
	case errors.Is(err, openhongguo.ErrTransport), errors.As(err, &syntax), errors.As(err, &jsonType):
		return trace.result(hongguoPlaybackFormat)
	default:
		return trace.result(hongguoPlaybackModelMissing)
	}
}

func (d *Downloader) resolveHongguoSDKPlayback(ctx context.Context, episodeID string) (providerMedia, error) {
	client, err := d.hongguoSDKClient()
	if err != nil {
		return providerMedia{}, err
	}
	trace := &hongguoSDKPlaybackTrace{episodeID: episodeID}
	playback, err := client.ResolvePlayback(context.WithValue(ctx, hongguoSDKPlaybackTraceKey{}, trace), episodeID, openhongguo.PlaybackOptions{})
	if ctx.Err() != nil {
		return providerMedia{}, ctx.Err()
	}
	var backoff *requestBackoff
	if errors.As(trace.network, &backoff) {
		return providerMedia{}, backoff
	}
	if err != nil && !errors.Is(err, openhongguo.ErrDRMProtected) || trace.failure != nil {
		return providerMedia{}, trace.sdkError(err)
	}
	if playback == nil || playback.EpisodeID != episodeID {
		return providerMedia{}, trace.result(hongguoPlaybackModelMissing)
	}
	media, failure := hongguoSDKPlaybackMedia(playback)
	if failure != nil {
		return providerMedia{}, trace.result(failure.kind)
	}
	return media, nil
}

func hongguoSDKPlaybackMedia(playback *sdkmodel.Playback) (providerMedia, *hongguoPlaybackFailure) {
	var expires time.Time
	if playback.ExpiresAt > 0 {
		expires = time.Unix(playback.ExpiresAt, 0)
	}
	streams := append([]sdkmodel.Stream(nil), playback.Streams...)
	quality := func(stream sdkmodel.Stream) int {
		if value, err := strconv.Atoi(hongguoQualityNumber.FindString(stream.Definition)); err == nil && value > 0 {
			return value
		}
		if stream.Width > 0 && (stream.Height <= 0 || stream.Width < stream.Height) {
			return stream.Width
		}
		return stream.Height
	}
	preferredCodec := func(stream sdkmodel.Stream) bool {
		return strings.EqualFold(stream.Codec, "h264") || strings.EqualFold(stream.Codec, "avc1")
	}
	sort.SliceStable(streams, func(i, j int) bool {
		left, right := streams[i], streams[j]
		if quality(left) != quality(right) {
			return quality(left) > quality(right)
		}
		if preferredCodec(left) != preferredCodec(right) {
			return preferredCodec(left)
		}
		return left.Bitrate > right.Bitrate
	})
	var key []byte
	if playback.Protected {
		if contentKey, err := openhongguo.ContentKey(playback); err == nil {
			key, _ = hex.DecodeString(contentKey.Hex)
		}
		if len(key) != 16 {
			key, _ = hongguoPlaybackContentKey(playback.KeyMaterial)
		}
	}
	var variants []providerMedia
	keyUnavailable := false
	for _, stream := range streams {
		if strings.EqualFold(stream.Codec, "bytevc2") || (stream.Dash && playback.AudioURL != "") {
			continue
		}
		if stream.Protected && (len(key) != 16 || (stream.Encryption != "" && !strings.EqualFold(stream.Encryption, "cenc-aes-ctr"))) {
			keyUnavailable = true
			continue
		}
		for _, address := range []string{stream.URL, stream.BackupURL} {
			if !isProviderHTTPMediaURL(address) || (stream.Dash && !providerMediaDASHURL(address)) {
				continue
			}
			parsed, _ := url.Parse(address)
			media := providerMedia{URL: address, Referer: "https://novel.snssdk.com/",
				Quality: quality(stream), Width: stream.Width, Height: stream.Height,
				Duration: time.Duration(playback.DurationSeconds) * time.Second, hls: stream.HLS,
				credentials: &providerMediaCredentials{origin: providerMediaOrigin(parsed), userAgent: "com.phoenix.read/71332", expires: expires}}
			if stream.Protected {
				media.CENCKey = key
			}
			variants = append(variants, media)
		}
	}
	if len(variants) == 0 {
		if keyUnavailable {
			return providerMedia{}, &hongguoPlaybackFailure{kind: hongguoPlaybackKey}
		}
		return providerMedia{}, &hongguoPlaybackFailure{kind: hongguoPlaybackTracks}
	}
	media := variants[0]
	media.Variants = variants
	return media, nil
}
