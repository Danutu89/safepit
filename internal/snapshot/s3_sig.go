package snapshot

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	emptySHA256     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	unsignedPayload = "UNSIGNED-PAYLOAD"
	sigAlgorithm    = "AWS4-HMAC-SHA256"
)

// signV4 signs req with AWS Signature Version 4 (service s3). It sets
// X-Amz-Date, X-Amz-Content-Sha256 and Authorization. payloadHash is the
// hex SHA-256 of the body, or "UNSIGNED-PAYLOAD" for streaming bodies.
//
// Only the crypto/hmac and sha256 packages are used: no AWS SDK.
func signV4(req *http.Request, payloadHash, region, accessKey, secret string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	if payloadHash == "" {
		payloadHash = emptySHA256
	}
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	// Canonical URI: every byte except unreserved and '/' is %XX encoded.
	uri := awsURIEncode(req.URL.Path, false)
	// Canonical query string: percent-encoded names/values sorted by name
	// then value.
	query := canonicalQuery(req.URL.Query())

	// Signed headers: host plus every request header except ones added or
	// rewritten by HTTP clients/proxies.
	vals := map[string]string{"host": req.Host}
	if vals["host"] == "" {
		vals["host"] = req.URL.Host
	}
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		switch lk {
		case "authorization", "user-agent", "accept-encoding", "connection", "content-length":
			continue
		}
		clean := make([]string, 0, len(vs))
		for _, v := range vs {
			clean = append(clean, collapseSpaces(v))
		}
		vals[lk] = strings.Join(clean, ",")
	}
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(vals[k])
		canonHeaders.WriteByte('\n')
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{
		req.Method,
		uri,
		query,
		canonHeaders.String(),
		signed,
		payloadHash,
	}, "\n")
	crHash := sha256.Sum256([]byte(canonical))
	scope := date + "/" + region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		sigAlgorithm,
		amzDate,
		scope,
		hex.EncodeToString(crHash[:]),
	}, "\n")
	key := deriveSigningKey(secret, date, region, "s3")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(stringToSign))
	signature := hex.EncodeToString(mac.Sum(nil))
	req.Header.Set("Authorization", sigAlgorithm+" Credential="+accessKey+"/"+scope+
		",SignedHeaders="+signed+",Signature="+signature)
}

func deriveSigningKey(secret, date, region, service string) []byte {
	h := func(key []byte, msg string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(msg))
		return m.Sum(nil)
	}
	kDate := h([]byte("AWS4"+secret), date)
	kRegion := h(kDate, region)
	kService := h(kRegion, service)
	return h(kService, "aws4_request")
}

// awsURIEncode implements the SigV4 URI encoding: unreserved characters
// (A-Z a-z 0-9 - _ . ~) stay as-is, everything else is %XX uppercase. When
// encodeSlash is false '/' is not encoded (canonical URI).
func awsURIEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0xf])
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	type kv struct{ k, v string }
	var pairs []kv
	for k, vs := range q {
		ek := awsURIEncode(k, true)
		if len(vs) == 0 {
			pairs = append(pairs, kv{ek, ""})
			continue
		}
		for _, v := range vs {
			pairs = append(pairs, kv{ek, awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func awsQueryURL(q url.Values) string { return canonicalQuery(q) }

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
