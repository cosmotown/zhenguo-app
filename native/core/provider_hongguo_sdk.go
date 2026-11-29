package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/adapters/filestore"
	"github.com/beilunyang/openhongguo/adapters/memstore"
	openhongguo "github.com/beilunyang/openhongguo/sdk"
	sdkmodel "github.com/beilunyang/openhongguo/sdk/model"
)

const hongguoSDKProfileFilename = "hongguo-sdk-profile.json"
const hongguoSDKMaxResponseBytes = 8 << 20

type hongguoSDKState struct {
	once   sync.Once
	client *openhongguo.Client
	err    error
}

type hongguoSDKTransport struct {
	downloader *Downloader
}

func (downloader *Downloader) hongguoSDKClient() (*openhongguo.Client, error) {
	app := downloader.hongguoClient()
	app.sdk.once.Do(func() {
		var profileStore openhongguo.ProfileStore = memstore.New()
		if dataDir := strings.TrimSpace(downloader.cfg.dataDir); dataDir != "" {
			profileStore = filestore.New(filepath.Join(dataDir, hongguoSDKProfileFilename))
		}
		app.sdk.client, app.sdk.err = openhongguo.NewClient(openhongguo.Options{
			Transport:    hongguoSDKTransport{downloader: downloader},
			ProfileStore: profileStore,
		})
	})
	return app.sdk.client, app.sdk.err
}

func (transport hongguoSDKTransport) Do(ctx context.Context, request *openhongguo.Request) (*openhongguo.Response, error) {
	if transport.downloader == nil || transport.downloader.client == nil || transport.downloader.limiter == nil {
		return nil, errors.New("红果 SDK 网络请求尚未初始化")
	}
	if request == nil || strings.TrimSpace(request.URL) == "" {
		return nil, errors.New("红果 SDK 请求无效")
	}
	httpRequest, err := http.NewRequestWithContext(ctx, request.Method, request.URL, bytes.NewReader(request.Body))
	if err != nil {
		return nil, err
	}
	for name, value := range request.Headers {
		httpRequest.Header.Set(name, value)
	}
	trace, _ := ctx.Value(hongguoSDKPlaybackTraceKey{}).(*hongguoSDKPlaybackTrace)
	if trace != nil {
		trace.begin(httpRequest.URL)
	}
	response, err := transport.downloader.doCatalogRequestWithTimeout(httpRequest, 25*time.Second)
	if err != nil {
		if trace != nil {
			trace.network = err
		}
		return nil, err
	}
	defer response.Body.Close()
	if trace != nil {
		trace.status = response.StatusCode
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, hongguoSDKMaxResponseBytes+1))
	if err != nil {
		if trace != nil {
			trace.network = err
		}
		return nil, err
	}
	if len(body) > hongguoSDKMaxResponseBytes {
		if trace != nil {
			trace.failure = trace.result(hongguoPlaybackFormat)
		}
		return nil, fmt.Errorf("红果 SDK 响应超过 %d 字节", hongguoSDKMaxResponseBytes)
	}
	if trace != nil {
		trace.inspect(body, response.Header.Get("Content-Encoding"))
	}
	headers := make(map[string]string, len(response.Header))
	for name, values := range response.Header {
		headers[name] = strings.Join(values, ",")
	}
	cookies := make(map[string]string)
	for _, cookie := range response.Cookies() {
		cookies[cookie.Name] = cookie.Value
	}
	return &openhongguo.Response{
		StatusCode: response.StatusCode,
		Headers:    headers,
		Body:       body,
		Cookies:    cookies,
	}, nil
}

func (downloader *Downloader) fetchHongguoSDKDetail(ctx context.Context, seriesID string) (hongguoDetailEntry, error) {
	client, err := downloader.hongguoSDKClient()
	if err != nil {
		return hongguoDetailEntry{}, err
	}
	details, err := client.GetSeriesBatch(ctx, []string{seriesID})
	if err != nil {
		return hongguoDetailEntry{}, err
	}
	if len(details) != 1 || details[0].Series == nil {
		return hongguoDetailEntry{}, errors.New("红果新版批量详情未返回所请求的剧集")
	}
	return parseHongguoSDKDetail(details[0], seriesID)
}

func parseHongguoSDKDetail(detail sdkmodel.SeriesDetail, seriesID string) (hongguoDetailEntry, error) {
	series := detail.Series
	if series == nil || series.ID != seriesID || !hongguoNumericID.MatchString(series.ID) {
		return hongguoDetailEntry{}, errors.New("红果新版批量详情返回了其他剧集")
	}
	if len(detail.Episodes) == 0 {
		return hongguoDetailEntry{}, errors.New("红果新版批量详情没有返回分集")
	}
	if series.EpisodeCount > len(detail.Episodes) {
		return hongguoDetailEntry{}, errors.New("红果新版批量详情未返回完整分集")
	}
	seenIDs := make(map[string]bool, len(detail.Episodes))
	seenNumbers := make(map[int]bool, len(detail.Episodes))
	chapters := make([]Chapter, 0, len(detail.Episodes))
	for _, episode := range detail.Episodes {
		if !hongguoNumericID.MatchString(episode.ID) {
			return hongguoDetailEntry{}, errors.New("红果新版批量详情返回了不支持的分集 ID")
		}
		if episode.SeriesID != "" && episode.SeriesID != seriesID {
			return hongguoDetailEntry{}, errors.New("红果新版批量详情包含其他剧集的分集")
		}
		if episode.Number < 1 || seenIDs[episode.ID] || seenNumbers[episode.Number] {
			return hongguoDetailEntry{}, errors.New("红果新版批量详情的分集编号无效或重复")
		}
		seenIDs[episode.ID] = true
		seenNumbers[episode.Number] = true
		chapters = append(chapters, Chapter{
			ID:             providerChapterID(sourceHongguo, seriesID, episode.ID),
			Source:         sourceHongguo,
			Title:          fmt.Sprintf("第%d集", episode.Number),
			VideoURL:       "hongguo-cenc://" + episode.ID,
			CurrentEpisode: rawEpisode(episode.Number),
		})
	}
	sort.Slice(chapters, func(i, j int) bool {
		return chapterEpisodeNumber(chapters[i], 0) < chapterEpisodeNumber(chapters[j], 0)
	})
	for index, chapter := range chapters {
		if chapterEpisodeNumber(chapter, index+1) != index+1 {
			return hongguoDetailEntry{}, errors.New("红果新版批量详情的分集列表不连续")
		}
	}
	count := series.EpisodeCount
	if count == 0 {
		count = len(chapters)
	}
	drama := hongguoSDKDrama(series)
	drama.TotalEpisode = count
	drama.EpisodeCount = count
	return hongguoDetailEntry{
		Drama:    drama,
		Chapters: chapters,
	}, nil
}

func hongguoSDKDrama(series *sdkmodel.Series) Drama {
	if series == nil {
		return Drama{}
	}
	releaseStatus := "unknown"
	switch series.Status {
	case sdkmodel.SeriesUpdating, sdkmodel.SeriesUpdatedToday:
		releaseStatus = "ongoing"
	case sdkmodel.SeriesEnd:
		releaseStatus = "finished"
	case sdkmodel.SeriesUpdateStopped:
		releaseStatus = "stopped"
	}
	category := ""
	score := ""
	tags := make([]string, 0, len(series.Rows))
	seen := map[string]bool{}
	for _, row := range series.Rows {
		value := strings.TrimSpace(row.Text)
		if value == "" {
			continue
		}
		if row.Kind == sdkmodel.InfoCategory && category == "" {
			category = value
		}
		if row.Kind == sdkmodel.InfoScore && score == "" {
			score = value
		}
		if row.Kind == sdkmodel.InfoTags || row.Kind == sdkmodel.InfoPlotTag || row.Kind == sdkmodel.InfoCategory {
			if !seen[value] {
				seen[value] = true
				tags = append(tags, value)
			}
		}
	}
	count := series.EpisodeCount
	remark := strings.TrimSpace(series.RightText)
	if remark == "" && count > 0 {
		remark = fmt.Sprintf("共%d集", count)
	}
	onlineDate := ""
	if !series.CreatedAt.IsZero() {
		onlineDate = series.CreatedAt.Format("2006-01-02")
	}
	heat := ""
	if series.Heat > 0 {
		heat = strconv.FormatInt(series.Heat, 10)
	}
	views := ""
	if series.PlayCount > 0 {
		views = strconv.FormatInt(series.PlayCount, 10)
	}
	return Drama{
		ID:            providerDramaID(sourceHongguo, series.ID),
		Source:        sourceHongguo,
		SourceID:      series.ID,
		Title:         series.Title,
		Name:          series.Title,
		Desc:          series.Description,
		Intro:         series.Description,
		Cover:         series.CoverURL,
		CoverURL:      series.CoverURL,
		TotalEpisode:  count,
		EpisodeCount:  count,
		ChannelName:   "红果",
		CategoryName:  category,
		Remark:        remark,
		Score:         score,
		Views:         views,
		Heat:          heat,
		OnlineDate:    onlineDate,
		Tags:          tags,
		ReleaseStatus: releaseStatus,
	}
}
