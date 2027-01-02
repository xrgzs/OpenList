package template

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	// Usually one of two
	driver.RootID
	// define other
	RefreshToken string `json:"refresh_token" help:"Provide a refresh token or an access token (at least 16 characters)"`
	FamilyID     string `json:"family_id" help:"Keep it empty if you want to use your personal drive"`
	SortRule     string `json:"sort_rule" type:"select" options:"name_asc,name_desc,time_asc,time_desc,size_asc,size_desc" default:"name_asc"`

	AccessToken string `json:"access_token" help:"Optional when a refresh token is provided; it is refreshed automatically when missing or too short"`

	// UploadZone overrides the upload endpoint: empty uses the zone the server
	// assigns to the account via GetZoneInfo (recommended), a short code picks
	// one of the built-in endpoints listed in builtinUploadZones.
	UploadZone string `json:"upload_zone" type:"select" options:",tj,hy,bj,sd,sx,hn" help:"Upload endpoint override. Leave empty to use the zone assigned to the account by the server (recommended). tj=tjupload.pan.wo.cn, hy=hyupload.pan.wo.cn, bj=bjupload.pan.wo.cn:30443, sd=sdupload.pan.wo.cn:30443, sx=sxupload.pan.wo.cn:30443, hn=hnupload.pan.wo.cn:30443. All upload traffic, including the access token, goes to the chosen host."`

	// UploadConcurrency is the number of parts of one file uploaded at the same
	// time. The server assembles out-of-order parts by partIndex, so only the
	// sending overlaps; the source is still read sequentially.
	UploadConcurrency int `json:"upload_concurrency" type:"number" default:"4" help:"Number of chunks of the same file uploaded concurrently (default 4, minimum 1). Each in-flight chunk (8 MiB, the last one up to about twice that) is buffered in memory per transferring file."`
}

var config = driver.Config{
	Name:              "WoPan",
	DefaultRoot:       "0",
	NoOverwriteUpload: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &Wopan{}
	})
}
