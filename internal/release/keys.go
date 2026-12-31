package release

// trustedKeys are the public keys whose signatures sp takes, one line each, as
// `sp release keygen` prints them. At most two: the current key, and while it is
// replaced, the next one (docs/DEVELOPMENT.md, "Signing releases").
//
// RELEASE-KEY-PLACEHOLDER: empty until the owner of the repository makes the
// key. A build without keys checks only the checksums of a release, and says
// so; a build with keys refuses a release that none of them signed.
var trustedKeys = []string{}
