package core

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	openhongguo "github.com/beilunyang/openhongguo/sdk"
	sdkmodel "github.com/beilunyang/openhongguo/sdk/model"
)

const hongguoSDKFixtureDetail = `{"code":0,"data":{"700001":{"video_data":{"series_id_str":"700001","series_title":"合成短剧","episode_cnt":2,"video_list":[{"vid":"800002","vid_index":1,"series_id":"700001"},{"vid":"800001","vid_index":0,"series_id":"700001"}]}}}}`

func hongguoSDKFixtureRegistration(request *http.Request) *http.Response {
	response := sourceFixtureResponse(request, http.StatusOK, `{"device_id_str":"8123456789012345678","install_id_str":"8234567890123456789"}`)
	response.Header.Add("Set-Cookie", "ttreq=synthetic-guest; Path=/; HttpOnly")
	return response
}

func TestHongguoSDKPlaybackReportsEmptyResponses(t *testing.T) {
	downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/service/2/device_register/":
			return hongguoSDKFixtureRegistration(request), nil
		case hongguoSDKPlaybackPath, hongguoSDKVideoTabPath, hongguoSDKSinglePath:
			return sourceFixtureResponse(request, http.StatusOK, ""), nil
		default:
			return nil, errors.New("unexpected request")
		}
	})
	_, err := downloader.resolveHongguoSDKPlayback(context.Background(), "800001")
	if err == nil || diagnosticFailureCode(err, http.StatusOK) != hongguoPlaybackEmpty ||
		!strings.Contains(err.Error(), "[V5] HTTP 200") || !strings.Contains(err.Error(), "[video_tab] HTTP 200") ||
		!strings.Contains(err.Error(), "[SDK 单集取流] HTTP 200") {
		t.Fatalf("all empty playback responses should appear in the diagnosis: %v", err)
	}
}

func TestHongguoSDKRegistersSignsAndPersistsBatchDetail(t *testing.T) {
	registrations, batches := 0, 0
	transport := sourceFixtureTransport(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/service/2/device_register/":
			registrations++
			body, _ := io.ReadAll(request.Body)
			if request.Method != http.MethodPost || len(body) < 6 || string(body[:2]) != "tc" || request.Header.Get("X-SS-STUB") == "" {
				t.Fatal("SDK registration lost its encoded body or headers")
			}
			return hongguoSDKFixtureRegistration(request), nil
		case "/novel/player/multi_video_detail/player/v1":
			batches++
			var body map[string]any
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body["series_id"] != "700001" || body["dr_scene"] != "player" {
				t.Fatal("SDK did not send the requested series to the batch endpoint", body, err)
			}
			for _, name := range []string{"X-Gorgon", "X-Medusa", "X-Helios", "X-Argus", "X-Ladon", "X-SS-STUB"} {
				if request.Header.Get(name) == "" {
					t.Error("missing SDK signature", name)
				}
			}
			if request.URL.Query().Get("device_id") != "8123456789012345678" || !strings.Contains(request.Header.Get("Cookie"), "ttreq=synthetic-guest") {
				t.Error("SDK did not reuse its registered guest")
			}
			return sourceFixtureResponse(request, http.StatusOK, hongguoSDKFixtureDetail), nil
		default:
			t.Fatal("SDK success unexpectedly used another endpoint", request.URL.Path)
			return nil, errors.New("unexpected request")
		}
	})
	downloader := sourceFixtureDownloader(t, transport)
	for range 2 {
		entry, err := downloader.hongguoAppDetail(context.Background(), "700001")
		if err != nil || entry.Drama.ID != "hongguo:700001" || entry.Drama.EpisodeCount != 2 || len(entry.Chapters) != 2 {
			t.Fatal("SDK detail was not accepted", entry, err)
		}
		for i, chapter := range entry.Chapters {
			id := fmt.Sprint(800001 + i)
			if chapter.ID != providerChapterID(sourceHongguo, "700001", id) || chapter.VideoURL != "hongguo-cenc://"+id || chapterEpisodeNumber(chapter, 0) != i+1 {
				t.Fatal("SDK vid or zero-based episode conversion changed", chapter)
			}
		}
	}
	if registrations != 1 || batches != 1 {
		t.Fatal("detail cache did not avoid duplicate requests", registrations, batches)
	}
	path := filepath.Join(downloader.cfg.dataDir, hongguoSDKProfileFilename)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("SDK profile was not saved privately", err)
	}
	restarted := sourceFixtureDownloader(t, transport)
	restarted.cfg.dataDir = downloader.cfg.dataDir
	if _, err := restarted.hongguoAppDetail(context.Background(), "700001"); err != nil || registrations != 1 || batches != 2 {
		t.Fatal("SDK guest did not survive restart", registrations, batches, err)
	}
}

func TestHongguoSDKRejectsUnsafeEpisodeLists(t *testing.T) {
	for _, sample := range []struct {
		name string
		edit func(*sdkmodel.SeriesDetail)
	}{
		{"missing-series", func(d *sdkmodel.SeriesDetail) { d.Series = nil }},
		{"foreign-series", func(d *sdkmodel.SeriesDetail) { d.Series.ID = "700002" }},
		{"empty", func(d *sdkmodel.SeriesDetail) { d.Episodes = nil }},
		{"incomplete", func(d *sdkmodel.SeriesDetail) { d.Series.EpisodeCount = 3 }},
		{"opaque-id", func(d *sdkmodel.SeriesDetail) { d.Episodes[1].ID = "opaque" }},
		{"foreign-episode", func(d *sdkmodel.SeriesDetail) { d.Episodes[1].SeriesID = "700002" }},
		{"duplicate-id", func(d *sdkmodel.SeriesDetail) { d.Episodes[1].ID = "800001" }},
		{"duplicate-number", func(d *sdkmodel.SeriesDetail) { d.Episodes[1].Number = 1 }},
		{"zero-number", func(d *sdkmodel.SeriesDetail) { d.Episodes[0].Number = 0 }},
		{"gap", func(d *sdkmodel.SeriesDetail) { d.Episodes[1].Number = 3 }},
	} {
		t.Run(sample.name, func(t *testing.T) {
			detail := sdkmodel.SeriesDetail{
				Series:   &sdkmodel.Series{SeriesSummary: sdkmodel.SeriesSummary{ID: "700001", EpisodeCount: 2}},
				Episodes: []sdkmodel.Episode{{ID: "800001", SeriesID: "700001", Number: 1}, {ID: "800002", SeriesID: "700001", Number: 2}},
			}
			sample.edit(&detail)
			if _, err := parseHongguoSDKDetail(detail, "700001"); err == nil {
				t.Fatal("unsafe detail was accepted")
			}
		})
	}
}

func TestHongguoSDKFailureFallsBackWithoutCachingInvalidDetail(t *testing.T) {
	for _, body := range []string{`{"code":0,"data":{}}`, strings.Replace(hongguoSDKFixtureDetail, `"episode_cnt":2`, `"episode_cnt":3`, 1), `invalid`} {
		batches, legacy := 0, 0
		downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
			switch request.URL.Path {
			case "/service/2/device_register/":
				return hongguoSDKFixtureRegistration(request), nil
			case "/novel/player/multi_video_detail/player/v1":
				batches++
				return sourceFixtureResponse(request, http.StatusOK, body), nil
			case "/novel/player/video_detail/v1/":
				legacy++
				if legacy == 1 {
					return sourceFixtureResponse(request, http.StatusOK, `{"code":0,"data":{"video_data":{"series_id_str":"700001","episode_cnt":2,"video_list":[]}}}`), nil
				}
				return sourceFixtureResponse(request, http.StatusOK, `{"code":0,"data":{"video_data":{"series_id_str":"700001","episode_cnt":1,"video_list":[{"vid":"800001","vid_index":1}]}}}`), nil
			default:
				t.Fatal("unexpected detail fallback", request.URL.Path)
				return nil, errors.New("unexpected request")
			}
		})
		if _, err := downloader.hongguoAppDetail(context.Background(), "700001"); err == nil {
			t.Fatal("incomplete SDK and legacy details were accepted")
		}
		entry, err := downloader.hongguoAppDetail(context.Background(), "700001")
		if err != nil || len(entry.Chapters) != 1 || batches != 2 || legacy != 2 {
			t.Fatal("failed details poisoned the cache or legacy fallback failed", batches, legacy, err)
		}
	}
}

func TestHongguoSDKCancellationDoesNotStartLegacyFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, context.Canceled
	})
	if _, err := downloader.hongguoAppDetail(ctx, "700001"); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("cancellation started more requests or lost its cause", calls, err)
	}
}

func TestHongguoSDKEpisodesKeepHDPlaybackQualityAndDownload(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprint("old-chapter=", old), func(t *testing.T) {
			var requestedIDs []string
			engine := sourceFixtureEngine(t, func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/service/2/device_register/":
					return hongguoSDKFixtureRegistration(request), nil
				case "/novel/player/multi_video_detail/player/v1":
					return sourceFixtureResponse(request, http.StatusOK, hongguoSDKFixtureDetail), nil
				case hongguoSDKPlaybackPath:
					reader, err := gzip.NewReader(request.Body)
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Close()
					var body map[string]any
					if err := json.NewDecoder(reader).Decode(&body); err != nil {
						t.Fatal(err)
					}
					biz := nestedMap(body, "biz_param")
					if request.Header.Get("Content-Encoding") != "gzip" ||
						request.URL.Query().Get("version_code") != "74332" ||
						biz["device_level"] != float64(1) || body["dr_scene"] != "player" ||
						!strings.Contains(request.Header.Get("Cookie"), "ttreq=synthetic-guest") ||
						request.Header.Get("X-Medusa") == "" {
						t.Fatal("V5 request lost its protocol fields, signature or guest cookie")
					}
					ids := anyList(nestedMap(body, "mixed_video_id_map")["1004"])
					if len(ids) != 1 || ids[0] != "800002" {
						t.Fatal("playback did not use the SDK episode vid", body)
					}
					requestedIDs = append(requestedIDs, fmt.Sprint(ids[0]))
					model := `{"video_id":"vod-file-id","video_list":{"high":{"main_url":"https://media.example.test/high.mp4","vheight":1080,"codec_type":"h264"},"mid":{"main_url":"https://media.example.test/mid.mp4","vheight":720,"codec_type":"h264"}}}`
					return sourceFixtureResponse(request, http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"1004":{"800002":{"video_model":%q}}}}`, model)), nil
				case "/mid.mp4":
					if request.Header.Get("User-Agent") != "com.phoenix.read/71332" {
						t.Error("SDK chapter download lost the original media headers")
					}
					return sourceFixtureResponse(request, http.StatusOK, strings.Repeat("synthetic-media", 100)), nil
				default:
					t.Fatal("unexpected playback, image or public low-quality request", request.URL.Path)
					return nil, errors.New("unexpected request")
				}
			})
			_, chapters, err := engine.downloader.fetchHongguoChapters(context.Background(), "700001")
			if err != nil || len(chapters) != 2 {
				t.Fatal("SDK chapter loading failed", err)
			}
			chapter := chapters[1]
			if old {
				chapter.ID, chapter.VideoURL = "hongguo:700001:old-vod", "hongguo-cenc://old-vod"
			}
			for _, quality := range []int{0, 720} {
				plan, err := engine.nativeResolve(context.Background(), nativeInput{Drama: nativeDrama{ID: "hongguo:700001", Source: sourceHongguo}, Chapter: chapter, Index: 2, Quality: quality})
				if err != nil {
					t.Fatal("new or recovered chapter playback failed", err)
				}
				want := 1080
				if quality > 0 {
					want = quality
				}
				if plan.Quality != want || !reflect.DeepEqual(plan.Qualities, []int{1080, 720}) || plan.Headers["User-Agent"] != "com.phoenix.read/71332" {
					t.Fatal("HD, manual qualities or playback headers regressed", plan)
				}
				engine.nativeReleasePlayback(plan.Session)
			}
			t.Cleanup(func() { engine.stream.server.Close() })
			job := nativeDownloadJob{ID: nativeDownloadID("hongguo:700001", 2), Drama: nativeDrama{ID: "hongguo:700001", Source: sourceHongguo}, Chapter: chapter, Index: 2, Quality: 720}
			result, err := engine.downloads.transfer(context.Background(), job)
			if err != nil || result.quality != 720 || len(requestedIDs) != 3 {
				t.Fatal("new or recovered chapter download lost ID or quality", result, requestedIDs, err)
			}
		})
	}
}

func TestHongguoSDKTransportPreservesStatusAndBoundsResponses(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(request.Body)
			if request.Method != http.MethodPost || request.URL.RawQuery != "signature=a%2Fb" || string(body) != "payload" || request.Header.Get("X-Gorgon") != "signed" {
				t.Fatal("SDK transport changed signed request bytes or headers")
			}
			content := "rate limited"
			if oversized {
				content = strings.Repeat("x", hongguoSDKMaxResponseBytes+1)
			}
			response := sourceFixtureResponse(request, http.StatusTooManyRequests, content)
			response.Header.Set("Retry-After", "3")
			response.Header.Add("Set-Cookie", "ttreq=synthetic-guest; Path=/")
			return response, nil
		})
		response, err := (hongguoSDKTransport{downloader: downloader}).Do(context.Background(), &openhongguo.Request{
			Method: http.MethodPost, URL: "https://api.example.test/?signature=a%2Fb", Body: []byte("payload"), Headers: map[string]string{"X-Gorgon": "signed"},
		})
		if oversized {
			if err == nil || response != nil {
				t.Fatal("oversized SDK response was accepted")
			}
		} else if err != nil || response.StatusCode != http.StatusTooManyRequests || response.Headers["Retry-After"] != "3" || response.Cookies["ttreq"] != "synthetic-guest" {
			t.Fatal("SDK could not inspect HTTP status, retry headers or guest cookies", response, err)
		}
	}
}

func TestHongguoOldChapterNeverGuessesAnotherEpisode(t *testing.T) {
	for _, episode := range []int{0, 3} {
		calls := 0
		downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New("unexpected network request")
		})
		downloader.hongguoClient().details["700001"] = hongguoDetailEntry{Chapters: []Chapter{{VideoURL: "hongguo-cenc://800001", CurrentEpisode: rawEpisode(1)}}, ExpiresAt: time.Now().Add(time.Minute)}
		_, err := downloader.resolveHongguoMedia(context.Background(), Task{DramaID: "hongguo:700001", Chapter: Chapter{VideoURL: "hongguo-cenc://old-vod"}, Index: episode})
		if err == nil || calls != 0 {
			t.Fatal("old chapter guessed an unavailable episode", episode, calls, err)
		}
	}
}

func TestHongguoSDKPlaybackClassifiesFailuresWithoutLegacyAttempts(t *testing.T) {
	for _, sample := range []struct {
		name, body, code string
		status           int
	}{
		{"authorization", "", hongguoPlaybackAuth, 401},
		{"access denied", "", hongguoPlaybackDenied, 403},
		{"rate limit", "", hongguoPlaybackRate, 429},
		{"login business code", `{"code":101108,"message":"secret fixture"}`, hongguoPlaybackAuth, 200},
		{"permission business code", `{"code":0,"BaseResp":{"StatusCode":101141}}`, hongguoPlaybackDenied, 200},
		{"verification", `{"code":111}`, hongguoPlaybackVerify, 200},
		{"unknown business code", `{"code":"987654","message":"secret fixture"}`, hongguoPlaybackBusiness, 200},
		{"invalid JSON", "<html>secret fixture</html>", hongguoPlaybackFormat, 200},
		{"malformed JSON model", `{"data":{"800001":{"video_model":"{invalid"}}}`, hongguoPlaybackFormat, 200},
		{"missing model", `{"code":0,"data":{}}`, hongguoPlaybackModelMissing, 200},
		{"foreign episode", `{"data":{"vid":"800002","video_model":{"video_list":{"hi":{"main_url":"https://media.example.test/a.mp4"}}}}}`, hongguoPlaybackModelMissing, 200},
	} {
		t.Run(sample.name, func(t *testing.T) {
			playbackCalls := 0
			downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/service/2/device_register/":
					return hongguoSDKFixtureRegistration(request), nil
				case hongguoSDKPlaybackPath:
					playbackCalls++
					return sourceFixtureResponse(request, sample.status, sample.body), nil
				default:
					t.Fatal("unexpected fallback", request.URL.Path)
					return nil, errors.New("unexpected fallback")
				}
			})
			_, err := downloader.resolveHongguoAppMedia(context.Background(), "800001")
			var failure *hongguoPlaybackFailure
			if !errors.As(err, &failure) || failure.status != sample.status ||
				diagnosticFailureCode(err, sample.status) != sample.code || playbackCalls != 1 || strings.Contains(err.Error(), "secret fixture") {
				t.Fatalf("wrong diagnostic or retry count: %v, %d", err, playbackCalls)
			}
		})
	}
}

func TestHongguoSDKPlaybackEmptyResponseUsesSignedSingleEpisodeFallback(t *testing.T) {
	var paths []string
	downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/service/2/device_register/":
			return hongguoSDKFixtureRegistration(request), nil
		case hongguoSDKPlaybackPath:
			paths = append(paths, request.URL.Path)
			return sourceFixtureResponse(request, http.StatusOK, " \r\n"), nil
		case hongguoSDKVideoTabPath:
			paths = append(paths, request.URL.Path)
			return sourceFixtureResponse(request, http.StatusOK, ""), nil
		case hongguoSDKSinglePath:
			paths = append(paths, request.URL.Path)
			payload, _ := io.ReadAll(request.Body)
			if !strings.Contains(string(payload), "800001") || request.Header.Get("X-Argus") == "" || request.Header.Get("X-Medusa") == "" {
				t.Fatal("single-episode fallback lost its requested episode or signature")
			}
			return sourceFixtureResponse(request, http.StatusOK, `{"data":{"video_model":{"video_id":"vod-id","video_list":{"high":{"main_url":"https://media.example.test/high.mp4","definition":"1080p"}}}}}`), nil
		default:
			t.Fatal("unexpected fallback", request.URL.Path)
			return nil, errors.New("unexpected fallback")
		}
	})
	media, err := downloader.resolveHongguoAppMedia(context.Background(), "800001")
	if err != nil || media.Quality != 1080 || !reflect.DeepEqual(paths, []string{hongguoSDKPlaybackPath, hongguoSDKPlaybackPath, hongguoSDKVideoTabPath, hongguoSDKSinglePath}) {
		t.Fatalf("unexpected playback result or fallback order: %v, %d, %v", err, media.Quality, paths)
	}
}

func TestHongguoSDKPlaybackVideoTabPreservesEpisodeValidation(t *testing.T) {
	for _, sample := range []struct {
		vid, code string
	}{
		{"800001", ""},
		{"800002", hongguoPlaybackModelMissing},
	} {
		t.Run(sample.vid, func(t *testing.T) {
			downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/service/2/device_register/":
					return hongguoSDKFixtureRegistration(request), nil
				case hongguoSDKPlaybackPath:
					return sourceFixtureResponse(request, http.StatusNotFound, ""), nil
				case hongguoSDKVideoTabPath:
					if request.Method != http.MethodGet || request.URL.Query().Get("video_id") != "800001" {
						t.Fatal("video_tab did not request the selected episode")
					}
					return sourceFixtureResponse(request, http.StatusOK, fmt.Sprintf(`{"data":{"video_model_data":{"800001":{"vid":%q,"video_model":{"video_list":{"high":{"main_url":"https://media.example.test/high.mp4","definition":"1080p"}}}}}}}`, sample.vid)), nil
				default:
					t.Fatal("unexpected fallback", request.URL.Path)
					return nil, errors.New("unexpected fallback")
				}
			})
			media, err := downloader.resolveHongguoAppMedia(context.Background(), "800001")
			if sample.code == "" {
				if err != nil || media.Quality != 1080 {
					t.Fatalf("video_tab model was not accepted: %v, %d", err, media.Quality)
				}
			} else if err == nil || diagnosticFailureCode(err, http.StatusOK) != sample.code {
				t.Fatalf("video_tab model for another episode was not rejected: %v", err)
			}
		})
	}
}

func TestHongguoSDKPlaybackKeepsCENCAndSkipsUnsupportedStreams(t *testing.T) {
	const fixture = `{"data":{"1004":{"800001":{"video_model":{"video_list":{"high":{"main_url":"https://media.example.test/stream.m3u8?token=a%2Fb","backup_url":"https://backup.example.test/stream.m3u8","definition":"1080p","codec_type":"h264","encrypt_info":{"encrypt":true,"encryption_method":"cenc-aes-ctr","spade_a":"m78T+Vu+EvdZvhL1X7kR90G6DvVfpSbcXaUm3luiJdyloGNsfXFwd2A="}},"unsupported":{"main_url":"https://media.example.test/video.mp4","definition":"2160p","codec_type":"bytevc2","encrypt":true}}}}}}}`
	downloader := sourceFixtureDownloader(t, func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/service/2/device_register/":
			return hongguoSDKFixtureRegistration(request), nil
		case hongguoSDKPlaybackPath:
			return sourceFixtureResponse(request, http.StatusOK, fixture), nil
		default:
			t.Fatal("unexpected fallback", request.URL.Path)
			return nil, errors.New("unexpected fallback")
		}
	})
	media, err := downloader.resolveHongguoAppMedia(context.Background(), "800001")
	if err != nil || media.Quality != 1080 || len(media.CENCKey) != 16 || len(media.Variants) != 2 ||
		media.URL != "https://media.example.test/stream.m3u8?token=a%2Fb" || !media.isHLS() {
		t.Fatalf("invalid protected playback mapping: %v, %d, %d", err, media.Quality, len(media.Variants))
	}
}
