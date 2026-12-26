package qwenwork

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	cosyScene      = "qwork"
	cosyClientType = "6"
	cosyVersion    = "2.0"
	cosyAppKey     = "qwork"
)

func buildCosyHeaders(targetURL string, cred ResolvedCredential, body string, unixSec int64) (http.Header, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, err
	}
	pathWithQuery := u.RequestURI()
	ts := strconv.FormatInt(unixSec, 10)
	md5Sum := md5.Sum([]byte(body))
	bodyMD5 := hex.EncodeToString(md5Sum[:])

	signInput := strings.Join([]string{
		"GET",
		pathWithQuery,
		bodyMD5,
		ts,
		cosyVersion,
		cosyAppKey,
		cred.Token,
	}, "\n")
	h := sha256.Sum256([]byte(signInput))
	sig := base64.StdEncoding.EncodeToString(h[:])

	headers := http.Header{
		"Authorization":      {"Bearer COSY." + cred.Token},
		"Accept":             {"application/json"},
		"User-Agent":         {UserAgentApp},
		"Cosy-Scene":         {cosyScene},
		"Cosy-Clienttype":    {cosyClientType},
		"Cosy-Version":       {cosyVersion},
		"Cosy-Timestamp":     {ts},
		"Cosy-Signature":     {sig},
		"Cosy-User-Id":       {cred.UID},
		"X-Qwenwork-Version": {ClientVersion},
	}
	return headers, nil
}
