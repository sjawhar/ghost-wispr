package oauthrefusal

import (
	"errors"
	"net/http"

	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/httpoutage"
)

func Outage(status int) bool {
	return httpoutage.Is(status)
}

func Refuses(status int) bool {
	return status >= 400 && status < 500 && !Outage(status)
}

func Refusal(err error) string {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) || retrieve.Response == nil || !Refuses(retrieve.Response.StatusCode) {
		return ""
	}
	return retrieve.ErrorCode
}

func EndsGrant(err error) bool {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) || retrieve.Response == nil || retrieve.ErrorCode != "invalid_grant" {
		return false
	}
	status := retrieve.Response.StatusCode
	return status == http.StatusBadRequest || status == http.StatusUnauthorized
}
