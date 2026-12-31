package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A region is an installation of its own: gateways, a database, a bucket and
// nodes. Regions share nothing, so a key opens something only in its own. For a
// client to know one address all the same, the region is in the key:
//
//	sp_<48 hex digits>       without --region, and every key from before it
//	sp_eu_<48 hex digits>    with --region eu
//
// The tokens that nodes join with have it in the same place. The secret has no
// "_", so one form can't be taken for the other. The region in a key only says
// where to look: what a key opens is decided by its hash alone.

// The beginnings of the tokens that say their region. The others are
// store.OwnJoinTokenPrefix and proto.BrowserTokenPrefix.
const (
	APIKeyPrefix    = "sp_"
	JoinTokenPrefix = "spj_"
)

const (
	// tokenBytes is how much of a token is random.
	tokenBytes = 24
	// shownDigits is how much of the random part a list of keys shows.
	shownDigits = 9
	// regionSetting is the settings row with the region of a database.
	regionSetting = "region"
)

const regionPattern = `[a-z][a-z0-9]{1,11}`

var (
	regionName  = regexp.MustCompile(`^` + regionPattern + `$`)
	regionToken = regexp.MustCompile(fmt.Sprintf(`^(?:sp|spj|spjo|spb)_(%s)_[0-9a-f]{%d}$`, regionPattern, 2*tokenBytes))
)

// CheckRegion checks --region. "" is an installation without one.
func CheckRegion(region string) error {
	if region == "" || regionName.MatchString(region) {
		return nil
	}
	return fmt.Errorf("--region %q: must be 2 to 12 lowercase letters and digits, beginning with a letter, such as eu", region)
}

// RegionOf returns the region in an API key, a join token or a browser token, ""
// for one that has none. It is the only place that reads it.
func RegionOf(token string) string {
	if m := regionToken.FindStringSubmatch(token); m != nil {
		return m[1]
	}
	return ""
}

// NewToken makes a token that begins with prefix, of region if that isn't "".
func NewToken(prefix, region string) string {
	b := make([]byte, tokenBytes)
	rand.Read(b)
	if region != "" {
		prefix += region + "_"
	}
	return prefix + hex.EncodeToString(b)
}

// NewAPIKey makes an API key of region, and what of it is stored to tell it from
// others: as much of the secret with a region as without.
func NewAPIKey(region string) (key, shown string) {
	key = NewToken(APIKeyPrefix, region)
	return key, key[:len(key)-2*tokenBytes+shownDigits]
}

// StoredRegion is the region of the servers on st, "" when they have none.
func StoredRegion(ctx context.Context, st store.Store) (string, error) {
	settings, ok := st.(store.SettingsStore)
	if !ok {
		return "", nil
	}
	region, err := settings.GetSetting(ctx, regionSetting)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	return region, err
}

// ClaimRegion has a server of region start on settings. The first one with a
// region gives it to the database, which keeps it: a server of another region,
// or of none, would make keys that send clients to the wrong place. A database
// without one takes it also while others serve, so that replicas can get the
// flag one at a time.
func ClaimRegion(ctx context.Context, settings store.SettingsStore, region string) error {
	if region != "" {
		if _, err := settings.SetSettingIfAbsent(ctx, regionSetting, region); err != nil {
			return err
		}
	}
	have, err := settings.GetSetting(ctx, regionSetting)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case region == "":
		return fmt.Errorf("this database is of region %s: start every gateway on it with --region=%s", have, have)
	case have != region:
		return fmt.Errorf("--region %s: this database is of region %s, and all gateways on it must have the same; a region has a database of its own", region, have)
	}
	return nil
}

// notHere is the answer for token, which nothing here knows: other, unless it
// says itself that it is of another region. A server without a region has no
// others beside it.
func (s *Server) notHere(token string, what string, other *apiError) *apiError {
	region := RegionOf(token)
	if s.cfg.Region == "" || region == "" || region == s.cfg.Region {
		return other
	}
	return &apiError{code: http.StatusUnauthorized, kind: proto.CodeWrongRegion, region: region,
		msg: fmt.Sprintf("this %s is of region %s, and this server is region %s", what, region, s.cfg.Region)}
}
