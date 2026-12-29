//go:build with_unifi

package unifi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"conduit/internal/httpsafe"
	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// unifiHTTPClient returns an HTTP client configured for UniFi API access.
// TLS verification is enabled by default. Set UNIFI_INSECURE_TLS=true to
// skip verification (e.g., for self-signed certs on local UniFi controllers).
func unifiHTTPClient() *http.Client {
	tlsConfig := &tls.Config{}

	if os.Getenv("UNIFI_INSECURE_TLS") == "true" {
		log.Printf("[UniFi] WARNING: TLS certificate verification disabled via UNIFI_INSECURE_TLS=true")
		tlsConfig.InsecureSkipVerify = true
	}

	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: tlsConfig,
		},
		Timeout: 10 * time.Second,
	}
}

// UniFiTool implements UniFi Network/Protect API functionality
type UniFiTool struct {
	services *types.ToolServices
}

// NewUniFiTool creates a new UniFi tool instance
func NewUniFiTool(services *types.ToolServices) *UniFiTool {
	return &UniFiTool{services: services}
}

func (t *UniFiTool) Name() string {
	return "UniFi"
}

func (t *UniFiTool) Description() string {
	return "UniFi Protect cameras."
}

func (t *UniFiTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"cameras", "show", "snapshot"},
				"description": "cameras lists them, show puts a live picture in front of the user, snapshot saves one still image to a file",
			},
			"camera": map[string]interface{}{
				"type":        "string",
				"description": "show: name or id, optional when there is only one camera; all, or several separated by commas, is one tile of them with a large lead picture. snapshot: name; without it, the first camera.",
			},
			"target": map[string]interface{}{
				"type":        "string",
				"enum":        showTargets,
				"description": "show: chat (default) is the conversation's canvas, tile a tile on the home screen",
			},
			"view": map[string]interface{}{
				"type":        "string",
				"enum":        showViews,
				"description": "show: picture (default), or timeline: what the cameras detected over a day (all of them unless camera names some)",
			},
			"label": map[string]interface{}{
				"type":        "string",
				"description": "show: caption instead of the camera's name",
			},
			"lead": map[string]interface{}{
				"type":        "string",
				"description": "show with several cameras: the one to keep large, instead of the one with the latest detection",
			},
			"refresh_seconds": map[string]interface{}{
				"type":        "number",
				"description": "show: how often the still picture refreshes, 2-3600 (default 10)",
			},
		},
		"required": []string{"action"},
	}
}

func (t *UniFiTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	action := toolargs.GetString(args, "action", "")
	camera := toolargs.GetString(args, "camera", "")
	system := toolargs.GetString(args, "system", "protect")

	switch action {
	case "snapshot":
		return t.getSnapshot(ctx, camera)
	case "cameras":
		// With the camera relay on, the list comes from it (the official
		// integration API); the environment-variable path is the fallback.
		if svc := t.cameraService(); svc != nil && svc.CameraStatus().Enabled {
			return t.relayCameras(ctx, svc)
		}
		return t.getCameras(ctx)
	case "show":
		return t.showCamera(ctx, args)
	case "devices":
		return t.getDevices(ctx, system)
	case "status":
		return t.getStatus(ctx, system)
	default:
		return types.NewErrorResult("invalid_action",
			fmt.Sprintf("Unknown action: %s", action)).
			WithParameter("action", action).
			WithAvailableValues([]string{"snapshot", "devices", "cameras", "status", "show"}), nil
	}
}

func (t *UniFiTool) getSnapshot(ctx context.Context, cameraName string) (*types.ToolResult, error) {
	// Get UniFi Protect credentials from environment
	unvrURL := os.Getenv("UNVR_URL")
	apiKey := os.Getenv("UNVR_API_KEY")

	if unvrURL == "" || apiKey == "" {
		return types.NewErrorResult("missing_credentials",
			"UNVR_URL and UNVR_API_KEY environment variables are required").
			WithSuggestions([]string{
				"Set UNVR_URL and UNVR_API_KEY environment variables",
				"Check secrets file configuration",
			}), nil
	}

	// First, get the list of cameras to find the camera ID
	cameras, err := t.fetchProtectCameras(unvrURL, apiKey)
	if err != nil {
		return types.NewErrorResult("api_error",
			fmt.Sprintf("Failed to fetch cameras: %v", err)), nil
	}

	// If no specific camera requested, use the first available camera
	var selectedCamera map[string]interface{}
	if cameraName == "" {
		if len(cameras) == 0 {
			return types.NewErrorResult("no_cameras",
				"No cameras available"), nil
		}
		selectedCamera = cameras[0]
	} else {
		// Find camera by name
		found := false
		for _, cam := range cameras {
			if name, ok := cam["name"].(string); ok && strings.EqualFold(name, cameraName) {
				selectedCamera = cam
				found = true
				break
			}
		}
		if !found {
			var cameraNames []string
			for _, cam := range cameras {
				if name, ok := cam["name"].(string); ok {
					cameraNames = append(cameraNames, name)
				}
			}
			return types.NewErrorResult("camera_not_found",
				fmt.Sprintf("Camera '%s' not found", cameraName)).
				WithParameter("camera", cameraName).
				WithAvailableValues(cameraNames), nil
		}
	}

	cameraID, ok := selectedCamera["id"].(string)
	if !ok {
		return types.NewErrorResult("invalid_camera_data",
			"Camera ID not found in API response"), nil
	}

	// Get snapshot from the camera
	snapshotURL := fmt.Sprintf("%s/proxy/protect/api/cameras/%s/snapshot", unvrURL, cameraID)

	client := unifiHTTPClient()

	req, err := http.NewRequestWithContext(ctx, "GET", snapshotURL, nil)
	if err != nil {
		return types.NewErrorResult("request_error",
			fmt.Sprintf("Failed to create request: %v", err)), nil
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))

	resp, err := client.Do(req)
	if err != nil {
		return types.NewErrorResult("network_error",
			fmt.Sprintf("Failed to fetch snapshot: %v", err)), nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return types.NewErrorResult("api_error",
			fmt.Sprintf("Snapshot request failed with status: %d", resp.StatusCode)), nil
	}

	// Save snapshot to temporary file
	snapshotData, err := httpsafe.ReadLimited(resp.Body, httpsafe.MediaBodyLimit) // conduit-31jg.7
	if err != nil {
		return types.NewErrorResult("read_error",
			fmt.Sprintf("Failed to read snapshot data: %v", err)), nil
	}

	tempFile := fmt.Sprintf("/tmp/unifi_snapshot_%s_%d.jpg",
		strings.ReplaceAll(selectedCamera["name"].(string), " ", "_"),
		time.Now().Unix())

	if err := os.WriteFile(tempFile, snapshotData, 0644); err != nil {
		return types.NewErrorResult("file_error",
			fmt.Sprintf("Failed to save snapshot: %v", err)), nil
	}

	return &types.ToolResult{
		Success: true,
		Content: fmt.Sprintf("Snapshot saved from camera '%s' to %s (%d bytes)",
			selectedCamera["name"], tempFile, len(snapshotData)),
		Data: map[string]interface{}{
			"camera_name": selectedCamera["name"],
			"camera_id":   cameraID,
			"file_path":   tempFile,
			"file_size":   len(snapshotData),
			"timestamp":   time.Now().Unix(),
		},
	}, nil
}

func (t *UniFiTool) getCameras(ctx context.Context) (*types.ToolResult, error) {
	unvrURL := os.Getenv("UNVR_URL")
	apiKey := os.Getenv("UNVR_API_KEY")

	if unvrURL == "" || apiKey == "" {
		return types.NewErrorResult("missing_credentials",
			"UNVR_URL and UNVR_API_KEY environment variables are required"), nil
	}

	cameras, err := t.fetchProtectCameras(unvrURL, apiKey)
	if err != nil {
		return types.NewErrorResult("api_error",
			fmt.Sprintf("Failed to fetch cameras: %v", err)), nil
	}

	// Format camera information
	var cameraList []map[string]interface{}
	for _, cam := range cameras {
		cameraInfo := map[string]interface{}{
			"name":   cam["name"],
			"id":     cam["id"],
			"type":   cam["type"],
			"state":  cam["state"],
			"online": cam["isConnected"],
		}
		if ip, ok := cam["host"]; ok {
			cameraInfo["ip"] = ip
		}
		cameraList = append(cameraList, cameraInfo)
	}

	camerasJSON, _ := json.MarshalIndent(cameraList, "", "  ")

	return &types.ToolResult{
		Success: true,
		Content: string(camerasJSON),
		Data: map[string]interface{}{
			"cameras": cameraList,
			"count":   len(cameraList),
		},
	}, nil
}

func (t *UniFiTool) getDevices(ctx context.Context, system string) (*types.ToolResult, error) {
	// Implementation for network devices would go here
	return types.NewErrorResult("not_implemented",
		"Device listing not yet implemented"), nil
}

func (t *UniFiTool) getStatus(ctx context.Context, system string) (*types.ToolResult, error) {
	// Implementation for system status would go here
	return types.NewErrorResult("not_implemented",
		"Status checking not yet implemented"), nil
}

func (t *UniFiTool) fetchProtectCameras(unvrURL, apiKey string) ([]map[string]interface{}, error) {
	client := unifiHTTPClient()

	url := fmt.Sprintf("%s/proxy/protect/api/cameras", unvrURL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", apiKey))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API request failed with status: %d", resp.StatusCode)
	}

	var cameras []map[string]interface{}
	if err := json.NewDecoder(httpsafe.LimitReader(resp.Body, httpsafe.APIBodyLimit)).Decode(&cameras); err != nil {
		return nil, err
	}

	return cameras, nil
}

// SelfTest verifies the UniFiTool is functional by checking credentials and connectivity.
func (t *UniFiTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()

	if opts == nil {
		opts = types.DefaultSelfTestOptions()
	}

	result := &types.SelfTestResult{
		Status:   types.SelfTestStatusOK,
		TestedAt: time.Now(),
	}

	deps := []types.DependencyStatus{}

	// Check UNVR_URL environment variable
	unvrURL := os.Getenv("UNVR_URL")
	urlDep := types.DependencyStatus{
		Name:     "UNVR_URL",
		Required: true,
	}

	if unvrURL == "" {
		urlDep.Available = false
		urlDep.Status = "not_set"
		urlDep.Message = "UNVR_URL environment variable is not set"
	} else {
		urlDep.Available = true
		urlDep.Status = "configured"
		if opts.Verbose {
			urlDep.Message = unvrURL
		}
	}
	deps = append(deps, urlDep)

	// Check UNVR_API_KEY environment variable
	apiKey := os.Getenv("UNVR_API_KEY")
	keyDep := types.DependencyStatus{
		Name:     "UNVR_API_KEY",
		Required: true,
	}

	if apiKey == "" {
		keyDep.Available = false
		keyDep.Status = "not_set"
		keyDep.Message = "UNVR_API_KEY environment variable is not set"
	} else {
		keyDep.Available = true
		keyDep.Status = "configured"
		if opts.Verbose {
			keyDep.Message = fmt.Sprintf("API key set (%d chars)", len(apiKey))
		}
	}
	deps = append(deps, keyDep)

	// Check TLS configuration
	tlsDep := types.DependencyStatus{
		Name:     "TLS",
		Required: false,
	}
	tlsDep.Available = true
	if os.Getenv("UNIFI_INSECURE_TLS") == "true" {
		tlsDep.Status = "insecure"
		tlsDep.Message = "TLS verification disabled (UNIFI_INSECURE_TLS=true)"
	} else {
		tlsDep.Status = "secure"
		tlsDep.Message = "TLS verification enabled"
	}
	deps = append(deps, tlsDep)

	// The camera relay (config `cameras`) behind the show action. It has
	// its own credentials in the config, so show does not need the
	// environment variables above.
	relayDep := types.DependencyStatus{Name: "camera_relay", Required: false}
	showOK := false
	if svc := t.cameraService(); svc == nil {
		relayDep.Status = "off"
		relayDep.Message = "cameras are off (config cameras.enabled)"
	} else if st := svc.CameraStatus(); !st.Enabled {
		relayDep.Status = "not_running"
		relayDep.Message = st.Reason
	} else {
		relayDep.Available = true
		relayDep.Status = "running"
		relayDep.Message = fmt.Sprintf("%d live stream(s) running", st.ActiveStreams)
		showOK = true
		if opts.CheckDependencies {
			if _, err := svc.CameraList(ctx); err != nil {
				relayDep.Available = false
				relayDep.Status = "unreachable"
				relayDep.Message = err.Error()
				showOK = false
			}
		}
	}
	deps = append(deps, relayDep)
	defer func() {
		// Whatever the environment-variable path concluded, show (and the
		// camera list) work exactly when the relay does.
		drop := func(list []string, name string) []string {
			out := list[:0:0]
			for _, v := range list {
				if v != name {
					out = append(out, v)
				}
			}
			return out
		}
		if showOK {
			result.Capabilities = append(drop(drop(result.Capabilities, "show"), "cameras"), "cameras", "show")
			result.UnavailableCapabilities = drop(drop(result.UnavailableCapabilities, "show"), "cameras")
			if result.Status == types.SelfTestStatusFailed {
				result.Status = types.SelfTestStatusDegraded
				result.Message = "Camera relay running (cameras, show); UNVR_URL/UNVR_API_KEY not set, so snapshot is unavailable"
			}
			if opts.IncludeExamples {
				result.Examples = append(result.Examples, types.ToolExample{
					Name:        "Show a camera",
					Description: "Put a camera's live picture on the conversation's canvas",
					Args:        map[string]interface{}{"action": "show", "camera": "Front Door"},
					Expected:    "The client draws the camera and opens the live view on a tap",
				}, types.ToolExample{
					Name:        "Camera as a home tile",
					Description: "Keep a camera on the home screen",
					Args:        map[string]interface{}{"action": "show", "camera": "Front Door", "target": "tile"},
					Expected:    "A home tile with the camera's current picture",
				})
			}
		} else {
			result.UnavailableCapabilities = append(drop(result.UnavailableCapabilities, "show"), "show")
		}
	}()

	result.Dependencies = deps

	// Determine overall status based on credentials
	if unvrURL == "" || apiKey == "" {
		result.Status = types.SelfTestStatusFailed
		result.Message = "UniFi credentials not configured"
		result.Capabilities = []string{}
		result.UnavailableCapabilities = []string{"snapshot", "cameras", "devices", "status"}
		result.Suggestions = []string{
			"Set UNVR_URL environment variable (e.g., https://192.168.1.1)",
			"Set UNVR_API_KEY environment variable with your UniFi Protect API key",
			"Optionally set UNIFI_INSECURE_TLS=true for self-signed certificates",
		}
	} else {
		// Credentials are configured, try to verify connectivity if requested
		if opts.CheckDependencies {
			// Attempt a lightweight API call to verify credentials
			_, err := t.fetchProtectCameras(unvrURL, apiKey)
			if err != nil {
				result.Status = types.SelfTestStatusDegraded
				result.Message = fmt.Sprintf("UniFi credentials configured but API test failed: %v", err)
				result.Capabilities = []string{}
				result.UnavailableCapabilities = []string{"snapshot", "cameras", "devices", "status"}
				result.Suggestions = []string{
					"Verify UNVR_URL is correct and reachable",
					"Verify UNVR_API_KEY is valid",
					"Check network connectivity to UniFi controller",
					"If using self-signed certs, set UNIFI_INSECURE_TLS=true",
				}

				if opts.Verbose {
					result.Details = map[string]interface{}{
						"error":    err.Error(),
						"unvr_url": unvrURL,
					}
				}
			} else {
				result.Status = types.SelfTestStatusOK
				result.Message = "UniFi Protect connected and functional"
				result.Capabilities = []string{"snapshot", "cameras"}
				result.UnavailableCapabilities = []string{"devices", "status"} // Not yet implemented

				if opts.Verbose {
					result.Details = map[string]interface{}{
						"unvr_url":     unvrURL,
						"insecure_tls": os.Getenv("UNIFI_INSECURE_TLS") == "true",
					}
				}
			}
		} else {
			result.Status = types.SelfTestStatusOK
			result.Message = "UniFi credentials configured (connectivity not tested)"
			result.Capabilities = []string{"snapshot", "cameras"}
			result.UnavailableCapabilities = []string{"devices", "status"} // Not yet implemented
		}
	}

	result.TestDuration = time.Since(start)

	if opts.IncludeExamples && result.IsFunctional() {
		result.Examples = []types.ToolExample{
			{
				Name:        "List cameras",
				Description: "Get a list of all UniFi Protect cameras",
				Args: map[string]interface{}{
					"action": "cameras",
				},
				Expected: "Returns JSON list of cameras with name, ID, state, and connection status",
			},
			{
				Name:        "Take snapshot",
				Description: "Capture a snapshot from a specific camera",
				Args: map[string]interface{}{
					"action": "snapshot",
					"camera": "Front Door",
				},
				Expected: "Saves snapshot to /tmp and returns file path",
			},
			{
				Name:        "Snapshot from first camera",
				Description: "Take a snapshot from the first available camera",
				Args: map[string]interface{}{
					"action": "snapshot",
				},
				Expected: "Captures from default camera when no camera specified",
			},
		}
	}

	return result
}
