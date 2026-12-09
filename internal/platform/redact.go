package platform

import "regexp"

var (
	webhookPath = regexp.MustCompile(`/webhooks/(\d+)/[A-Za-z0-9_.\-]+`)
	bearer      = regexp.MustCompile(`Bearer [A-Za-z0-9_.\-=+/]+`)
	urlish      = regexp.MustCompile(`https?://[^\s"']+`)
	userinfo    = regexp.MustCompile(`//[^/@\s]+@`)
	query       = regexp.MustCompile(`\?.*$`)
)
