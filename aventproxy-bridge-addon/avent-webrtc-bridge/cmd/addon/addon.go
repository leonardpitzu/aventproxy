package addon

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"avent-webrtc-bridge/pkg/core"
	"avent-webrtc-bridge/pkg/rtsp"
	"avent-webrtc-bridge/pkg/storage"
	"avent-webrtc-bridge/pkg/tuya"
)

// BridgeConfig is the app's options: built by the HA integration in
// custom_components/philips_avent/payload.py::build_bridge_config, set through
// the Supervisor, and written by it to /data/options.json before each start.
// A field added here also needs an entry in the app's config.yaml schema, or
// the Supervisor drops it.
type BridgeConfig struct {
	SigningKey  string `json:"signing_key"`
	SID         string `json:"sid"`
	Ecode       string `json:"ecode"`
	Partner     string `json:"partner"`
	AppKey      string `json:"app_key"`
	DeviceID    string `json:"device_id"`
	PackageName string `json:"package_name"`
	APIHost     string `json:"api_host"`
	UID         string `json:"uid"`
	Talkback    bool   `json:"talkback"`
	BridgePort  int    `json:"bridge_port"`
	// Bind is the address the RTSP server listens on. Empty, as an older
	// integration leaves it, means every interface.
	Bind    string   `json:"bind"`
	Cameras []Camera `json:"cameras"`
}

// Camera is one entry under "cameras" in the JSON.
type Camera struct {
	ID        string `json:"camera_id"`
	Name      string `json:"camera_name"`
	ProductID string `json:"product_id"`
	// LocalKey and Password drive the LAN path: the monitor's P2P login is
	// md5(Password + "||" + LocalKey). Empty for entries written by an older
	// integration, which simply means cloud-only for that camera.
	LocalKey string `json:"local_key"`
	Password string `json:"password"`
	// LanIP is Home Assistant's own discovery result, reused so the bridge does
	// not contend with it for the broadcast socket.
	LanIP string `json:"lan_ip"`
}

// canStreamLocally reports whether the camera can be reached without the cloud.
func (c Camera) canStreamLocally() bool {
	return c.LocalKey != "" && c.Password != ""
}

// missingCloudSetting names the first setting the cloud path lacks, or "".
func missingCloudSetting(cfg BridgeConfig) string {
	for _, s := range []struct{ name, value string }{
		{"signing_key", cfg.SigningKey},
		{"sid", cfg.SID},
		{"app_key", cfg.AppKey},
		{"device_id", cfg.DeviceID},
		{"ecode", cfg.Ecode},
		{"partner", cfg.Partner},
	} {
		if s.value == "" {
			return s.name
		}
	}
	return ""
}

// accountID names the account the cameras belong to: the monitor expects it in
// a local offer, and the stored cameras are filed under it. It comes from the
// configuration, so a start with and without internet is the same start. Only a
// configuration written by an older integration lacks it, and then the cloud is
// asked once.
func accountID(cfg BridgeConfig, ask func() (*tuya.UserInfoResult, error)) (string, error) {
	if cfg.UID != "" {
		return cfg.UID, nil
	}
	if missing := missingCloudSetting(cfg); missing != "" {
		return "", fmt.Errorf("no uid in the config, and no %s to ask the cloud for it", missing)
	}
	core.Logger.Info().Msg("No account id in the config, asking the cloud once")
	userInfo, err := ask()
	if err != nil {
		return "", fmt.Errorf("no uid in the config, and the cloud did not give it: %w", err)
	}
	return userInfo.ID, nil
}

// forgetOtherAccounts drops what earlier runs stored under another name. Up to
// 2.6.0 that was the account's email whenever the cloud answered, and a camera
// left behind there would be found first, with its old key and address.
func forgetOtherAccounts(sm *storage.StorageManager, uid string) error {
	users, err := sm.ListUsers()
	if err != nil {
		return err
	}
	for _, user := range users {
		if user.Region == storageRegion && user.Email != uid {
			if err := sm.RemoveUser(user.Region, user.Email); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadConfig(path string) (BridgeConfig, error) {
	var cfg BridgeConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// CameraWithPath pairs a Camera with the RTSP path it will be served on.
type CameraWithPath struct {
	Camera
	Path string
}

// assignPaths sanitizes each camera's name into an RTSP path and filters out
// invalid entries. Behavior:
//   - skip entries with empty camera_id (warn);
//   - skip later entries that repeat a previously-seen camera_id (warn): a single
//     physical device must not be registered twice;
//   - when two distinct cameras sanitize to the same path, the second one gets
//     a suffix derived from up to 6 characters of its camera_id (warn).
func assignPaths(cams []Camera) []CameraWithPath {
	out := make([]CameraWithPath, 0, len(cams))
	seenIDs := make(map[string]bool, len(cams))
	seenPaths := make(map[string]bool, len(cams))
	for _, cam := range cams {
		if cam.ID == "" {
			core.Logger.Warn().Msgf("Camera config invalid: missing camera_id, skipping name=%q", cam.Name)
			continue
		}
		if seenIDs[cam.ID] {
			core.Logger.Warn().Msgf("Duplicate camera_id %q, skipping repeated entry name=%q", cam.ID, cam.Name)
			continue
		}
		seenIDs[cam.ID] = true

		basePath := storage.SanitizeRTSPPath(cam.Name, cam.ID)
		path := basePath
		if seenPaths[path] {
			suffix := cam.ID
			if len(suffix) > 6 {
				suffix = suffix[:6]
			}
			path = basePath + "_" + suffix
			i := 2
			for seenPaths[path] {
				path = fmt.Sprintf("%s_%s_%d", basePath, suffix, i)
				i++
			}
			core.Logger.Warn().Msgf("Path collision on %s, falling back to %s", basePath, path)
		}
		seenPaths[path] = true
		out = append(out, CameraWithPath{Camera: cam, Path: path})
	}
	return out
}

// validateConfig rejects what cannot serve anything. The cloud settings are only
// required when no camera can be reached without them.
func validateConfig(cfg BridgeConfig) error {
	if len(cfg.Cameras) == 0 {
		return fmt.Errorf("cameras list is empty: nothing to serve")
	}
	for _, cam := range cfg.Cameras {
		if cam.canStreamLocally() {
			return nil
		}
	}
	if missing := missingCloudSetting(cfg); missing != "" {
		return fmt.Errorf("%s is required: no camera has a local key and password", missing)
	}
	return nil
}

// storageRegion marks what this command stores, next to the regions that the
// login commands use.
const storageRegion = "addon"

var storageManager *storage.StorageManager

func SetStorageManager(sm *storage.StorageManager) {
	storageManager = sm
}

func NewAddonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "addon",
		Short: "Run the multi-camera bridge configured by the HA integration",
		Long: `Read the options the Philips Avent HA integration set for this app and
serve every camera in them from one RTSP server, each on its own path.

Example:
  avent-webrtc-bridge addon --config /data/options.json`,
		RunE: runAddon,
	}
	cmd.Flags().String("config", "", "Path to the app's options JSON")
	cmd.MarkFlagRequired("config")
	return cmd
}

func runAddon(cmd *cobra.Command, args []string) error {
	cfgPath, _ := cmd.Flags().GetString("config")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.Cameras) == 0 {
		// A fresh install has no options yet. Exiting would only have run.sh
		// start the bridge again every few seconds; the integration restarts
		// the app once it has set them.
		core.Logger.Info().Msg("No cameras configured yet, waiting for the Philips Avent integration to set this app's options")
		<-sig
		return nil
	}
	return serve(cfgPath, cfg, sig)
}

// serve runs every camera in the config until a shutdown signal arrives.
func serve(cfgPath string, cfg BridgeConfig, sig <-chan os.Signal) error {
	if err := validateConfig(cfg); err != nil {
		return fmt.Errorf("invalid config %s: %w", cfgPath, err)
	}

	port := cfg.BridgePort
	if port == 0 {
		port = 38554
	}

	apiHost := tuya.NormalizeAPIHost(cfg.APIHost)
	client := tuya.NewMobileSDKClient(cfg.SigningKey, cfg.SID, cfg.AppKey, cfg.DeviceID, "071d81fa")
	client.BaseURL = tuya.APIBaseURL(apiHost)
	client.Ecode = cfg.Ecode
	client.PartnerIdentity = cfg.Partner
	client.PackageName = cfg.PackageName

	// Nothing here checks the cloud. It is the fallback, used by a stream whose
	// monitor does not answer locally, and that is when its state matters: an
	// outage during this start must not cost the fallback for the whole run.
	uid, err := accountID(cfg, client.GetUserInfo)
	if err != nil {
		return err
	}
	client.UID = uid
	userKey := storageRegion + "_" + strings.ReplaceAll(strings.ReplaceAll(uid, "@", "_at_"), ".", "_")

	session := &tuya.SessionData{
		LoginResult: &tuya.LoginResult{Uid: uid},
		ServerHost:  apiHost,
		Region:      storageRegion,
	}
	if err := forgetOtherAccounts(storageManager, uid); err != nil {
		core.Logger.Warn().Msgf("Could not clear cameras stored earlier: %v", err)
	}
	if err := storageManager.SaveUser(storageRegion, uid, session); err != nil {
		core.Logger.Warn().Msgf("Could not save user session: %v", err)
	}

	camsWithPath := assignPaths(cfg.Cameras)
	if len(camsWithPath) == 0 {
		return fmt.Errorf("no valid cameras after filtering, refusing to start")
	}

	infos := make([]storage.CameraInfo, 0, len(camsWithPath))
	pathLog := make([]string, 0, len(camsWithPath))
	localCapable := 0
	for _, c := range camsWithPath {
		infos = append(infos, storage.CameraInfo{
			DeviceID:   c.ID,
			DeviceName: c.Name,
			Category:   "sp",
			ProductID:  c.ProductID,
			RTSPPath:   c.Path,
			UserKey:    userKey,
			LocalKey:   c.LocalKey,
			Password:   c.Password, LanIP: c.LanIP, UID: uid,
		})
		pathLog = append(pathLog, c.Path)

		local := c.canStreamLocally()
		if local {
			localCapable++
		}
		core.Logger.Info().Msgf("Camera registered: id=%s name=%s path=%s local=%t", c.ID, c.Name, c.Path, local)
	}

	if err := storageManager.UpdateCamerasForUser(userKey, infos); err != nil {
		core.Logger.Warn().Msgf("Could not save cameras: %v", err)
	}

	server := rtsp.NewRTSPServer(port, storageManager)
	server.Host = cfg.Bind
	paths := "local network first, cloud fallback"
	if missing := missingCloudSetting(cfg); missing == "" {
		server.MobileClient = client
	} else {
		core.Logger.Info().Msgf("No %s in the config: no cloud fallback", missing)
		paths = "local network only"
	}
	server.Talkback = cfg.Talkback
	if cfg.Talkback {
		core.Logger.Info().Msg("Two-way audio enabled: the monitor's speaker opens while a client sends its microphone")
	}
	if err := server.Start(); err != nil {
		return fmt.Errorf("start RTSP server: %w", err)
	}
	core.Logger.Info().Msgf("Serving %d cameras on port %d, %d of them locally (%s): %s",
		len(infos), port, localCapable, paths, strings.Join(pathLog, " "))

	<-sig

	core.Logger.Info().Msg("Shutting down...")
	server.Stop()
	return nil
}
