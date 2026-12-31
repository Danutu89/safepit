package snapshot

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
)

// spacesPrefix has a space for each sandbox, "sandboxes/<id>/", and nothing else.
const spacesPrefix = "sandboxes/"

// SpaceLister is implemented by stores that several nodes share. One node alone
// can't tell what in them is still needed.
type SpaceLister interface {
	// Spaces returns the ids of the sandboxes that have something in the store, a
	// page of them. after is "" for the first page and then what the last call
	// returned as next, until that is "". An id may be on two pages, and a name that
	// is not an id is returned as well: somebody else may have put it there.
	Spaces(ctx context.Context, after string) (ids []string, next string, err error)
}

// Spaces implements SpaceLister. The objects themselves are not listed: a sandbox
// may have thousands.
func (s *S3) Spaces(ctx context.Context, after string) ([]string, string, error) {
	full := spacesPrefix
	if s.Config.Prefix != "" {
		full = s.Config.Prefix + "/" + full
	}
	q := url.Values{"list-type": {"2"}, "prefix": {full}, "delimiter": {"/"}}
	if after != "" {
		q.Set("continuation-token", after)
	}
	res, err := s.listPage(ctx, q)
	if err != nil {
		return nil, "", err
	}
	if res.IsTruncated && (res.NextContinuationToken == "" || res.NextContinuationToken == after) {
		return nil, "", errors.New("snapshot/s3: list: truncated without a usable continuation token")
	}
	var ids []string
	add := func(key string) error {
		rest, ok := strings.CutPrefix(key, full)
		if !ok {
			return errors.New("snapshot/s3: list: the answer is about another prefix")
		}
		if id, _, ok := strings.Cut(rest, "/"); ok && id != "" {
			ids = append(ids, id)
		}
		return nil
	}
	for _, p := range res.CommonPrefixes {
		if err := add(p.Prefix); err != nil {
			return nil, "", err
		}
	}
	for _, c := range res.Contents { // all of them, from a store without delimiter
		if err := add(c.Key); err != nil {
			return nil, "", err
		}
	}
	slices.Sort(ids)
	next := ""
	if res.IsTruncated {
		next = res.NextContinuationToken
	}
	return slices.Compact(ids), next, nil
}

var _ SpaceLister = (*S3)(nil)
