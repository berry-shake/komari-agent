package server

import (
	"bytes"
	"encoding/json"
	"github.com/komari-monitor/komari-agent/utils"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/komari-monitor/komari-agent/dnsresolver"
	monitoring "github.com/komari-monitor/komari-agent/monitoring/unit"
	"github.com/komari-monitor/komari-agent/protocol/transport"
	v2 "github.com/komari-monitor/komari-agent/protocol/v2"
	"github.com/komari-monitor/komari-agent/update"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig

// basicInfoRefresh asks the periodic uploader to report now. A dynamic public
// IP usually changes together with a lost connection, so reconnects request an
// upload instead of waiting for the next interval. Requests made while one is
// pending are merged.
var basicInfoRefresh = make(chan struct{}, 1)

// preConnectUploadFailed records whether the upload made just before
// connecting failed, in which case the first connection reports again.
var preConnectUploadFailed atomic.Bool

func requestBasicInfoRefresh() {
	select {
	case basicInfoRefresh <- struct{}{}:
	default:
	}
}

func DoUploadBasicInfoWorks() {
	ticker := time.NewTicker(time.Duration(flags.InfoReportInterval) * time.Minute)
	defer ticker.Stop()
	uploadBasicInfoWhen(ticker.C, basicInfoRefresh, uploadBasicInfo)
}

// uploadBasicInfoWhen uploads on every tick and refresh request, one at a
// time, until refresh is closed.
func uploadBasicInfoWhen(tick <-chan time.Time, refresh <-chan struct{}, upload func() error) {
	for {
		requested := false
		select {
		case <-tick:
		case _, ok := <-refresh:
			if !ok {
				return
			}
			requested = true
		}
		if err := upload(); err != nil {
			log.Println("Error uploading basic info:", err)
		} else if requested {
			log.Println("Basic info uploaded after reconnect")
		}
	}
}

func UpdateBasicInfo() {
	err := uploadBasicInfo()
	preConnectUploadFailed.Store(err != nil)
	if err != nil {
		log.Println("Error uploading basic info:", err)
	} else {
		log.Println("Basic info uploaded successfully")
	}
}
func uploadBasicInfo() error {
	cpu := monitoring.Cpu()

	osname := monitoring.OSName()
	kernelVersion := monitoring.KernelVersion()
	ipv4, ipv6, _ := monitoring.GetIPAddress()

	data := map[string]interface{}{
		"cpu_name":           cpu.CPUName,
		"cpu_cores":          cpu.CPUCores,
		"cpu_physical_cores": cpu.CPUPhysicalCores,
		"arch":               cpu.CPUArchitecture,
		"os":                 osname,
		"kernel_version":     kernelVersion,
		"ipv4":               ipv4,
		"ipv6":               ipv6,
		"mem_total":          monitoring.Ram().Total,
		"swap_total":         monitoring.Swap().Total,
		"disk_total":         monitoring.Disk().Total,
		"gpu_name":           monitoring.GpuName(),
		"virtualization":     monitoring.Virtualized(),
		"version":            update.CurrentVersion,
	}

	// 尝试上传完整数据
	err := tryUploadData(data)
	if err != nil {
		// 兼容 <= 1.0.2
		delete(data, "kernel_version")
		// 兼容 <= 1.2.0
		delete(data, "cpu_physical_cores")
		err = tryUploadData(data)
		if err != nil {
			return err
		}
	}
	return nil
}

func tryUploadData(data map[string]interface{}) error {
	protocolVersion := uploadProtocolVersion()
	if protocolVersion >= 2 {
		err := tryUploadDataWithProtocol(data, 2)
		if shouldFallbackToV1(2, err) {
			log.Printf("v2 basic info failed %d consecutive protocol attempts, falling back to v1", v2ProtocolFallbackThreshold)
			setConnectionProtocolVersion(1)
			return tryUploadDataWithProtocol(data, 1)
		}
		return err
	}
	return tryUploadDataWithProtocol(data, 1)
}

func tryUploadDataWithProtocol(data map[string]interface{}, protocolVersion int) error {
	endpoint := strings.TrimSuffix(flags.Endpoint, "/") + "/api/clients/uploadBasicInfo"
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if protocolVersion >= 2 {
		endpoint = strings.TrimSuffix(flags.Endpoint, "/") + "/api/clients/v2/rpc"
		payload = v2.BuildBasicInfoPayload(data)
	}
	body := payload
	compressed := false
	if protocolVersion >= 2 && !flags.DisableCompression {
		if gz, err := transport.GzipBytes(payload); err == nil {
			body = gz
			compressed = true
		}
	}

	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Token", flags.Token)
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}

	// 添加Cloudflare Access头部
	if flags.CFAccessClientID != "" && flags.CFAccessClientSecret != "" {
		req.Header.Set("CF-Access-Client-Id", flags.CFAccessClientID)
		req.Header.Set("CF-Access-Client-Secret", flags.CFAccessClientSecret)
	}

	client := dnsresolver.GetHTTPClient(30 * time.Second)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, err := utils.ReadBounded(resp.Body, utils.MaxMessageBytes)
	if err != nil {
		return err
	}
	message := string(respBody)

	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: message}
	}
	if protocolVersion >= 2 {
		if len(bytes.TrimSpace(respBody)) > 0 {
			if _, err := parseV2Response(respBody); err != nil {
				return err
			}
		}
		resetV2ProtocolFailures(protocolVersion)
	}

	return nil
}
