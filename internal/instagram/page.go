package instagram

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
)

// pageConfig is what the web client is configured with when the inbox page
// loads. Instagram writes it into the page as JSON script tags holding
// module definitions: ["ModuleName", [dependencies], {values}, id].
type pageConfig struct {
	ViewerID     string // the account's numeric Instagram id
	ViewerFBID   string // the id the gateway knows the account by
	MessagingID  string // the id messages name the account by
	Username     string
	AppID        string
	GatewayAppID string
	DeviceID     string
	LSD          string // form token of every request
	DTSG         string // form token of a signed-in session
}

var jsonScript = regexp.MustCompile(`(?s)<script\b[^>]*\btype="application/json"[^>]*>(.*?)</script>`)

var errNoConfig = errors.New("instagram: the page holds no client configuration")

// parsePage collects the client configuration from a page. A signed-out page
// parses too, with an empty ViewerID.
func parsePage(page []byte) (*pageConfig, error) {
	modules := map[string]json.RawMessage{
		"PolarisViewer":          nil,
		"CurrentUserInitialData": nil,
		"DGWWebConfig":           nil,
		"IGDMqttWebDeviceID":     nil,
		"LSD":                    nil,
		"DTSGInitData":           nil,
		"DTSGInitialData":        nil,
	}
	for _, m := range jsonScript.FindAllSubmatch(page, -1) {
		collectModules(m[1], modules)
	}

	var (
		viewer struct {
			ID   string `json:"id"`
			Data struct {
				FBID     string `json:"fbid"`
				Username string `json:"username"`
			} `json:"data"`
		}
		user struct {
			AppID       string `json:"APP_ID"`
			MessagingID string `json:"IG_USER_EIMU"`
		}
		gateway struct {
			AppID string `json:"appId"`
		}
		device struct {
			ClientID string `json:"clientId"`
		}
		lsd, dtsg, dtsgInitial struct {
			Token string `json:"token"`
		}
	)
	for name, dst := range map[string]any{
		"PolarisViewer":          &viewer,
		"CurrentUserInitialData": &user,
		"DGWWebConfig":           &gateway,
		"IGDMqttWebDeviceID":     &device,
		"LSD":                    &lsd,
		"DTSGInitData":           &dtsg,
		"DTSGInitialData":        &dtsgInitial,
	} {
		if raw := modules[name]; raw != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				return nil, errors.New("instagram: unexpected shape of page module " + name)
			}
		}
	}
	if lsd.Token == "" || gateway.AppID == "" || device.ClientID == "" {
		return nil, errNoConfig
	}
	cfg := &pageConfig{
		ViewerID:     viewer.ID,
		ViewerFBID:   viewer.Data.FBID,
		MessagingID:  user.MessagingID,
		Username:     viewer.Data.Username,
		AppID:        user.AppID,
		GatewayAppID: gateway.AppID,
		DeviceID:     device.ClientID,
		LSD:          lsd.Token,
		DTSG:         dtsg.Token,
	}
	if cfg.DTSG == "" {
		cfg.DTSG = dtsgInitial.Token
	}
	if cfg.AppID == "" {
		cfg.AppID = cfg.GatewayAppID
	}
	return cfg, nil
}

// collectModules walks a JSON value and stores the first definition of each
// module named in want. The definitions sit at varying depths, so the shape
// is matched rather than a path.
func collectModules(raw json.RawMessage, want map[string]json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return
	}
	switch raw[0] {
	case '{':
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for _, v := range fields {
				collectModules(v, want)
			}
		}
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return
		}
		if len(items) >= 3 && items[0][0] == '"' && items[2][0] == '{' {
			var name string
			if json.Unmarshal(items[0], &name) == nil {
				if have, ok := want[name]; ok {
					if have == nil {
						want[name] = items[2]
					}
					return
				}
			}
		}
		for _, v := range items {
			collectModules(v, want)
		}
	}
}
