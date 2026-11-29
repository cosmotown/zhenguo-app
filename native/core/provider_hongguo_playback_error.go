package core

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const (
	hongguoPlaybackEmpty          = "PLAYBACK_EMPTY"
	hongguoPlaybackModelMissing   = "PLAYBACK_MODEL_MISSING"
	hongguoPlaybackFormat         = "PLAYBACK_FORMAT"
	hongguoPlaybackAuth           = "PLAYBACK_AUTH"
	hongguoPlaybackDenied         = "PLAYBACK_ACCESS_DENIED"
	hongguoPlaybackDeviceRejected = "PLAYBACK_DEVICE_REJECTED"
	hongguoPlaybackVerify         = "PLAYBACK_VERIFICATION_REQUIRED"
	hongguoPlaybackRate           = "PLAYBACK_RATE_LIMITED"
	hongguoPlaybackBusiness       = "PLAYBACK_BUSINESS"
	hongguoPlaybackUnavailable    = "PLAYBACK_ENDPOINT_UNAVAILABLE"
	hongguoPlaybackHTTP           = "PLAYBACK_HTTP"
	hongguoPlaybackNetwork        = "PLAYBACK_NETWORK"
	hongguoPlaybackContent        = "PLAYBACK_CONTENT_UNAVAILABLE"
	hongguoPlaybackTracks         = "PLAYBACK_TRACKS_UNSUPPORTED"
	hongguoPlaybackKey            = "PLAYBACK_KEY_UNAVAILABLE"
)

type hongguoPlaybackFailure struct {
	kind, endpoint, business, host string
	status                         int
	cause                          error
}

func (failure *hongguoPlaybackFailure) Unwrap() error { return failure.cause }

func (failure *hongguoPlaybackFailure) Error() string {
	message := map[string]string{
		hongguoPlaybackEmpty:          "红果高清接口返回空响应",
		hongguoPlaybackModelMissing:   "红果高清接口未返回所请求分集的可用播放模型",
		hongguoPlaybackFormat:         "红果高清接口响应格式异常",
		hongguoPlaybackAuth:           "红果高清接口身份验证失败或需要登录",
		hongguoPlaybackDenied:         "红果高清接口拒绝访问",
		hongguoPlaybackDeviceRejected: "红果高清接口拒绝当前匿名设备",
		hongguoPlaybackVerify:         "红果高清接口要求额外验证",
		hongguoPlaybackRate:           "红果高清接口限流",
		hongguoPlaybackBusiness:       "红果高清接口返回业务错误",
		hongguoPlaybackUnavailable:    "红果高清接口路径不可用",
		hongguoPlaybackHTTP:           "红果高清接口请求失败",
		hongguoPlaybackNetwork:        "红果高清接口网络请求失败",
		hongguoPlaybackContent:        "红果高清接口返回分集不可用",
		hongguoPlaybackTracks:         "红果高清接口没有返回当前播放器支持的完整媒体流",
		hongguoPlaybackKey:            "红果高清接口没有返回可用的内容密钥",
	}[failure.kind]
	if failure.endpoint != "" {
		message += " [" + failure.endpoint + "]"
	}
	if failure.status != 0 {
		message += " HTTP " + strconv.Itoa(failure.status)
	}
	if failure.business != "" {
		message += "，业务码 " + failure.business
	}
	return message
}

func hongguoPlaybackHTTPFailure(status int, endpoint string) *hongguoPlaybackFailure {
	kind := hongguoPlaybackHTTP
	switch status {
	case http.StatusUnauthorized:
		kind = hongguoPlaybackAuth
	case http.StatusForbidden:
		kind = hongguoPlaybackDenied
	case http.StatusTooManyRequests:
		kind = hongguoPlaybackRate
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		kind = hongguoPlaybackUnavailable
	}
	return &hongguoPlaybackFailure{kind: kind, endpoint: endpoint, status: status}
}

var hongguoPlaybackSafeCode = regexp.MustCompile(`^(?:-?[0-9]{1,10}|auth_required|access_denied|signature_rejected|rate_limited)$`)

func hongguoPlaybackBusinessFailure(code string) *hongguoPlaybackFailure {
	kind := hongguoPlaybackBusiness
	code = strings.ToLower(code)
	switch code {
	case "401", "4001", "101108", "auth_required":
		kind = hongguoPlaybackAuth
	case "403", "110", "112", "101009", "101123", "101115", "101141", "access_denied", "signature_rejected":
		kind = hongguoPlaybackDenied
	case "263175", "263176":
		kind = hongguoPlaybackDeviceRejected
	case "111":
		kind = hongguoPlaybackVerify
	case "429", "100", "101143", "101144", "1000003", "rate_limited":
		kind = hongguoPlaybackRate
	}
	if !hongguoPlaybackSafeCode.MatchString(code) {
		code = ""
	}
	return &hongguoPlaybackFailure{kind: kind, status: http.StatusOK, business: code}
}

func hongguoPlaybackBusinessCode(envelope map[string]any) string {
	for _, code := range []string{
		mapString(envelope, "code"), mapString(envelope, "Code"), mapString(envelope, "status_code"),
		mapString(nestedMap(envelope, "BaseResp"), "StatusCode"),
	} {
		if code != "" && code != "0" {
			return code
		}
	}
	return ""
}

func (failure *hongguoPlaybackFailure) allowsLegacyFallback() bool {
	return failure.kind == hongguoPlaybackEmpty || failure.kind == hongguoPlaybackUnavailable
}

func hongguoPlaybackRouteError(primary, fallback error) error {
	return fmt.Errorf("%w（新版播放也失败：%s）", fallback, primary)
}
