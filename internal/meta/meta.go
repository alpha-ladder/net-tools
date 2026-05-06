// Package meta 收集容器/Pod 基础信息，作为 login 上报与 cast 元数据。
//
// 字段来源按优先级 fallback：env > /var/run/secrets/.../namespace > os.Hostname。
// 不读取 /proc/<pid>/environ、不扫挂载点、不发送宿主机网卡列表。
package meta

import (
	"net"
	"os"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"net-tools/internal/version"
)

// ClientInfo 由客户端在 login 时上报，服务端落 net_tools_sessions 表。
type ClientInfo struct {
	Hostname        string `json:"hostname"`
	PodName         string `json:"pod_name"`
	PodNamespace    string `json:"pod_namespace,omitempty"`
	PodIP           string `json:"pod_ip,omitempty"`
	PodUID          string `json:"pod_uid,omitempty"`
	NodeName        string `json:"node_name,omitempty"`
	ContainerName   string `json:"container_name,omitempty"`
	ClusterName     string `json:"cluster_name,omitempty"`
	KernelVersion   string `json:"kernel_version,omitempty"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	NetToolsVersion string `json:"net_tools_version"`
	Commit          string `json:"client_commit,omitempty"`
	BuildTime       string `json:"client_build_time,omitempty"`
}

// Collect 在登录前调用一次，收集运行容器的元信息。
func Collect() ClientInfo {
	host, _ := os.Hostname()

	info := ClientInfo{
		Hostname:        host,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		KernelVersion:   kernelRelease(),
		NetToolsVersion: version.Version,
		Commit:          version.Commit,
		BuildTime:       version.BuildTime,
	}

	info.PodName = firstNonEmpty(os.Getenv("POD_NAME"), host)
	info.PodNamespace = firstNonEmpty(os.Getenv("POD_NAMESPACE"), readSANamespace())
	info.PodIP = firstNonEmpty(os.Getenv("POD_IP"), primaryIPv4())
	info.PodUID = os.Getenv("POD_UID")
	info.NodeName = os.Getenv("NODE_NAME")
	info.ContainerName = firstNonEmpty(os.Getenv("CONTAINER_NAME"), os.Getenv("HOSTNAME"))
	info.ClusterName = firstNonEmpty(os.Getenv("CLUSTER_NAME"), os.Getenv("KUBE_CLUSTER"))
	return info
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return ""
}

func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}
	return cstr(u.Release[:])
}

func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

// readSANamespace 读取 K8s ServiceAccount 默认挂载的 namespace 文件。
// 业务 Pod 几乎一定挂这个文件（除非显式禁用 automountServiceAccountToken）。
func readSANamespace() string {
	const p = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// primaryIPv4 返回主网卡的 IPv4 地址，跳过 loopback。
// 拿不到则返回空。
func primaryIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 != nil {
			return ip4.String()
		}
	}
	return ""
}
