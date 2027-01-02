package template

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/OpenListTeam/wopan-sdk-go"
)

// do others that not defined in Driver interface

// builtinUploadZones maps the short upload_zone option values to their upload
// endpoints. The server assigns a zone per account through GetZoneInfo; these
// are known working endpoints that can be forced instead.
var builtinUploadZones = map[string]string{
	"tj": "https://tjupload.pan.wo.cn",
	"hy": "https://hyupload.pan.wo.cn",
	"bj": "https://bjupload.pan.wo.cn:30443",
	"sd": "https://sdupload.pan.wo.cn:30443",
	"sx": "https://sxupload.pan.wo.cn:30443",
	"hn": "https://hnupload.pan.wo.cn:30443",
}

// resolveUploadZone turns the upload_zone option into an upload endpoint. An
// empty value means the endpoint the server assigns to the account. A known
// short code picks a built-in endpoint, and a full https:// URL is accepted as
// a custom override. The upload request carries the access token as a plain
// form field, so a non-https URL is rejected instead of silently leaking it.
func resolveUploadZone(raw string) (string, error) {
	zone := strings.TrimSpace(raw)
	if zone == "" {
		return "", nil
	}
	if endpoint, ok := builtinUploadZones[strings.ToLower(zone)]; ok {
		return endpoint, nil
	}
	zone = strings.TrimSuffix(zone, "/")
	u, err := url.Parse(zone)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("upload zone must be one of tj, hy, bj, sd, sx, hn or a valid https:// URL, got %q", raw)
	}
	return zone, nil
}

func (d *Wopan) getSortRule() int {
	switch d.SortRule {
	case "name_asc":
		return wopan.SortNameAsc
	case "name_desc":
		return wopan.SortNameDesc
	case "time_asc":
		return wopan.SortTimeAsc
	case "time_desc":
		return wopan.SortTimeDesc
	case "size_asc":
		return wopan.SortSizeAsc
	case "size_desc":
		return wopan.SortSizeDesc
	default:
		return wopan.SortNameAsc
	}
}

func (d *Wopan) getSpaceType() string {
	if d.FamilyID == "" {
		return wopan.SpaceTypePersonal
	}
	return wopan.SpaceTypeFamily
}

// 20230607214351
func getTime(str string) (time.Time, error) {
	loc := time.FixedZone("UTC+8", 8*60*60)
	return time.ParseInLocation("20060102150405", str, loc)
}
