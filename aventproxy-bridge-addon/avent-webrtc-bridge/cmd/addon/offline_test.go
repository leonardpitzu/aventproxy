package addon

// The app starts the same with and without internet, and only an old
// configuration makes it ask the cloud for anything.

import (
	"errors"
	"testing"

	"avent-webrtc-bridge/pkg/storage"
	"avent-webrtc-bridge/pkg/tuya"
)

var localCamera = Camera{ID: "abc", Name: "Rex", LocalKey: "k", Password: "p"}

func fullCloud() BridgeConfig {
	return BridgeConfig{SigningKey: "sk", SID: "S", AppKey: "AK", DeviceID: "D", Ecode: "E", Partner: "P"}
}

func TestValidateConfig_LocalCameraNeedsNoCloud(t *testing.T) {
	if err := validateConfig(BridgeConfig{Cameras: []Camera{localCamera}}); err != nil {
		t.Fatalf("a camera with its own key was refused for the lack of an account: %v", err)
	}
}

func TestAccountID_ConfiguredIDNeverAsksTheCloud(t *testing.T) {
	cfg := fullCloud()
	cfg.UID = "uid-1"
	got, err := accountID(cfg, func() (*tuya.UserInfoResult, error) {
		t.Error("the cloud was asked for something the config says")
		return nil, errors.New("offline")
	})
	if err != nil || got != "uid-1" {
		t.Fatalf("accountID = %q, %v", got, err)
	}
}

func TestAccountID_OldConfigAsksOnce(t *testing.T) {
	got, err := accountID(fullCloud(), func() (*tuya.UserInfoResult, error) {
		return &tuya.UserInfoResult{ID: "uid-2", Email: "rex@example.invalid"}, nil
	})
	if err != nil || got != "uid-2" {
		t.Fatalf("accountID = %q, %v", got, err)
	}

	offline := errors.New("offline")
	if _, err := accountID(fullCloud(), func() (*tuya.UserInfoResult, error) { return nil, offline }); !errors.Is(err, offline) {
		t.Fatalf("error = %v, want the reason the cloud gave", err)
	}
	if _, err := accountID(BridgeConfig{}, func() (*tuya.UserInfoResult, error) {
		t.Error("asked the cloud without credentials")
		return nil, offline
	}); err == nil {
		t.Fatal("want an error when nothing names the account")
	}
}

func TestForgetOtherAccounts(t *testing.T) {
	t.Chdir(t.TempDir())
	sm, err := storage.NewStorageManager()
	if err != nil {
		t.Fatal(err)
	}
	save := func(region, name, userKey string) {
		t.Helper()
		if err := sm.SaveUser(region, name, &tuya.SessionData{}); err != nil {
			t.Fatal(err)
		}
		if err := sm.UpdateCamerasForUser(userKey, []storage.CameraInfo{{UserKey: userKey, RTSPPath: "/Rex"}}); err != nil {
			t.Fatal(err)
		}
	}
	save("addon", "rex@example.invalid", "addon_rex_at_example_invalid")
	save("addon", "uid-1", "addon_uid-1")
	save("eu", "rex@example.invalid", "eu_rex_at_example_invalid")

	if err := forgetOtherAccounts(sm, "uid-1"); err != nil {
		t.Fatal(err)
	}

	cameras, err := sm.GetAllCameras()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, c := range cameras {
		keys = append(keys, c.UserKey)
	}
	if len(keys) != 2 || keys[0] != "addon_uid-1" || keys[1] != "eu_rex_at_example_invalid" {
		t.Fatalf("cameras left under %v, want this account's and the other command's", keys)
	}
}
