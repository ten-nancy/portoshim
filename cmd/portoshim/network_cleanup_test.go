package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/containerd/pkg/netns"
	cni "github.com/containerd/go-cni"
	"github.com/ten-nancy/porto/src/api/go/porto"
	pb "github.com/ten-nancy/porto/src/api/go/porto/pkg/rpc"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestRemovePodSandboxNetwork(t *testing.T) {
	for _, scenario := range []string{"existing_netns", "missing_netns", "retry_after_restart", "missing_sandbox", "missing_config", "ignored_not_found", "host_network"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "existing_netns" && os.Getenv("PORTOSHIM_TEST_NETNS") != "1" {
				t.Skip("requires an isolated Linux mount/net namespace with CAP_SYS_ADMIN")
			}
			root := t.TempDir()
			oldCfg, oldParent := Cfg, parentCnt
			Cfg = &PortoshimConfig{}
			Cfg.CNI.BinDir = root
			Cfg.CNI.ConfDir = filepath.Join(root, "config")
			Cfg.CNI.NetnsDir = filepath.Join(root, "netns")
			Cfg.Portoshim.VolumesDir = filepath.Join(root, "volumes")
			parentCnt = ""
			once = sync.Once{}
			once.Do(func() {})
			t.Cleanup(func() { Cfg, parentCnt = oldCfg, oldParent; once = sync.Once{} })
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0700); err != nil {
					t.Fatal(err)
				}
			}
			id := "pod-abcd"
			nsPath := filepath.Join(Cfg.CNI.NetnsDir, "gone")
			if scenario == "existing_netns" {
				ns, err := netns.NewNetNS(Cfg.CNI.NetnsDir)
				if err != nil {
					t.Fatal(err)
				}
				nsPath = ns.GetPath()
				t.Cleanup(func() {
					if err := ns.Remove(); err != nil {
						t.Error(err)
					}
				})
			}
			result, fail := filepath.Join(root, "calls"), filepath.Join(root, "fail")
			stopped, cleaned := filepath.Join(root, "stopped"), filepath.Join(root, "cleaned")
			// Exercise the real go-cni Remove with a local plugin and a mocked Porto API.
			plugin := fmt.Sprintf(`#!/bin/sh
set -eu
test "$CNI_COMMAND" = DEL
test "$CNI_CONTAINERID" = pod-abcd
test "$CNI_IFNAME" = veth0
test -z "$CNI_NETNS"
test -f %q
case "$CNI_ARGS" in *K8S_POD_NAMESPACE=fixture*) ;; *) exit 11;; esac
case "$CNI_ARGS" in *K8S_POD_NAME=pod*) ;; *) exit 12;; esac
case "$CNI_ARGS" in *K8S_POD_UID=uid*) ;; *) exit 13;; esac
cat >> %q
if test -f %q; then
 cat %q
 exit 1
fi
touch %q
`, stopped, result, fail, fail, cleaned)
			if scenario == "existing_netns" {
				plugin = strings.Replace(plugin, `test -z "$CNI_NETNS"`, `test -e "$CNI_NETNS"`, 1)
			}
			write(filepath.Join(root, "fixture"), []byte(plugin))
			write(filepath.Join(root, "loopback"), []byte("#!/bin/sh\nexit 0\n"))
			if scenario != "missing_config" {
				write(filepath.Join(Cfg.CNI.ConfDir, "10-primary.conflist"), []byte(`{"cniVersion":"0.3.1","name":"primary","plugins":[{"type":"fixture","capabilities":{"io.kubernetes.cri.pod-annotations":true}}]}`))
			}
			if scenario == "retry_after_restart" {
				write(fail, []byte(`{"cniVersion":"0.3.1","code":42,"msg":"temporary DEL failure"}`))
			}
			if scenario == "ignored_not_found" {
				write(fail, []byte(`{"cniVersion":"0.3.1","code":42,"msg":"policy not found: retry required"}`))
			}
			active := scenario != "missing_sandbox"
			pc := porto.NewMockPortoAPI(gomock.NewController(t))
			pc.EXPECT().GetProperty(id, "net").DoAndReturn(func(_, _ string) (string, error) {
				if !active {
					return "", &porto.PortoError{Code: pb.EError_ContainerDoesNotExist}
				}
				if scenario == "host_network" {
					return "inherited", nil
				}
				return "netns " + filepath.Base(nsPath), nil
			}).AnyTimes()
			var labels []string
			for key, value := range convertToPortoLabels(map[string]string{"io.kubernetes.pod.namespace": "fixture", "io.kubernetes.pod.name": "pod", "io.kubernetes.pod.uid": "uid"}, map[string]string{"network": "fixture"}) {
				labels = append(labels, key+":"+value)
			}
			removeCalls := 1
			if scenario == "missing_sandbox" {
				removeCalls = 0
			} else if scenario == "retry_after_restart" {
				removeCalls = 2
			}
			if scenario != "host_network" {
				pc.EXPECT().GetProperty(id, "labels").Return(strings.Join(labels, ";"), nil).Times(removeCalls)
			}
			pc.EXPECT().StopTimeout(id, time.Duration(0)).DoAndReturn(func(string, time.Duration) error {
				write(stopped, nil)
				return nil
			}).Times(removeCalls)
			if scenario != "missing_sandbox" && scenario != "missing_config" {
				pc.EXPECT().Destroy(id).DoAndReturn(func(string) error {
					if scenario != "host_network" && scenario != "ignored_not_found" {
						if _, err := os.Stat(cleaned); err != nil {
							t.Fatal("Destroy before successful CNI DEL", err)
						}
					}
					if scenario == "existing_netns" {
						if _, err := os.Stat(nsPath); !os.IsNotExist(err) {
							t.Fatal("Destroy before netns cleanup")
						}
					}
					active = false
					return nil
				})
			}
			//nolint:sa1029
			ctx := context.WithValue(context.Background(), "portoClient", pc)
			//nolint:sa1029
			ctx = context.WithValue(ctx, "requestId", t.Name())
			remove := func() error {
				// Each call starts without in-memory CNI networks, as after a restart.
				network, err := cni.New(cni.WithPluginConfDir(Cfg.CNI.ConfDir), cni.WithPluginDir([]string{root}), cni.WithInterfacePrefix(ifPrefixName))
				if err != nil {
					t.Fatal(err)
				}
				m := &PortoshimRuntimeMapper{netPlugin: network}
				_, err = m.RemovePodSandbox(ctx, &v1.RemovePodSandboxRequest{PodSandboxId: id})
				return err
			}
			if scenario == "retry_after_restart" {
				if err := remove(); err == nil || !strings.Contains(err.Error(), "temporary DEL failure") || !active {
					t.Fatalf("failed DEL must preserve sandbox and report error: %v", err)
				}
				if err := os.Remove(fail); err != nil {
					t.Fatal(err)
				}
			}
			err := remove()
			if scenario == "missing_config" {
				if err == nil || !active {
					t.Fatal("missing configuration must block Destroy")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			before, readErr := os.ReadFile(result)
			if scenario == "host_network" || scenario == "missing_sandbox" {
				if !os.IsNotExist(readErr) {
					t.Fatal("unexpected CNI DEL")
				}
			} else if readErr != nil || !strings.Contains(string(before), `"network":"fixture"`) {
				t.Fatal("DEL did not receive pod annotations", string(before), readErr)
			}
			if scenario == "ignored_not_found" {
				// Accepted go-cni behavior: a matching plugin error is treated as success.
				if _, err := os.Stat(cleaned); !os.IsNotExist(err) {
					t.Fatal("fixture unexpectedly completed cleanup")
				}
			}
			if err := remove(); err != nil {
				t.Fatal("repeated Remove failed", err)
			}
			after, _ := os.ReadFile(result)
			if string(before) != string(after) {
				t.Fatal("repeated Remove invoked CNI after Destroy")
			}
		})
	}
}

// The create/host-network cases need no privileges. Network cases opt in only
// inside an isolated Linux mount/network namespace; Porto RPCs are mocked.
func TestRunPodSandboxResourceRollback(t *testing.T) {
	for _, scenario := range []string{"create_failure", "create_reply_lost", "start_failure", "container_gone", "nested_start_failure", "setup_failure", "canceled_start", "start_reply_lost", "portod_outage", "delete_failure", "success", "host_network"} {
		t.Run(scenario, func(t *testing.T) {
			usesNetwork := scenario != "create_failure" && scenario != "create_reply_lost" && scenario != "host_network"
			if usesNetwork && os.Getenv("PORTOSHIM_TEST_NETNS") != "1" {
				t.Skip("requires an isolated Linux mount/net namespace with CAP_SYS_ADMIN")
			}
			if usesNetwork {
				for _, tool := range []string{"ip", "nsenter"} {
					if _, err := exec.LookPath(tool); err != nil {
						t.Fatal(err)
					}
				}
			}
			root := t.TempDir()
			hostVeth := fmt.Sprintf("psrb%08x", uint32(time.Now().UnixNano()))
			if usesNetwork {
				t.Cleanup(func() { _ = exec.Command("ip", "link", "del", hostVeth).Run() })
			}
			oldCfg, oldParent := Cfg, parentCnt
			Cfg = &PortoshimConfig{}
			Cfg.CNI.BinDir = root
			Cfg.CNI.ConfDir = filepath.Join(root, "config")
			Cfg.CNI.NetnsDir = filepath.Join(root, "netns")
			Cfg.CNI.NetType = "netns"
			Cfg.Images.PauseImage = "fixture-pause"
			Cfg.Portoshim.VolumesDir = filepath.Join(root, "volumes")
			parentCnt = ""
			if scenario == "nested_start_failure" {
				Cfg.Porto.ParentContainer = "parent"
				parentCnt = "parent"
			}
			once = sync.Once{}
			once.Do(func() {})
			t.Cleanup(func() { Cfg, parentCnt = oldCfg, oldParent; once = sync.Once{} })
			write := func(path, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			exists := func(path string) bool {
				t.Helper()
				_, err := os.Stat(path)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				return err == nil
			}
			lease := filepath.Join(root, "lease")
			networkPath := filepath.Join(root, "network-path")
			containerID := filepath.Join(root, "container-id")
			calls := filepath.Join(root, "cni-calls")
			deleteFailure := filepath.Join(root, "fail-del")
			plugin := fmt.Sprintf(`#!/bin/sh
set -eu
lease=%q
network_path=%q
container_id=%q
calls=%q
fail_del=%q
scenario=%q
host_veth=%q
test "$CNI_CONTAINERID" = "$(cat "$container_id")"
test "$CNI_IFNAME" = veth0
case "$CNI_ARGS" in *K8S_POD_NAMESPACE=fixture*) ;; *) exit 11;; esac
case "$CNI_ARGS" in *K8S_POD_NAME=rollback*) ;; *) exit 12;; esac
case "$CNI_ARGS" in *K8S_POD_UID=uid*) ;; *) exit 13;; esac
input=$(cat)
case "$input" in *'"network":"fixture"'*) ;; *) exit 14;; esac
printf '%%s\n' "$CNI_COMMAND" >> "$calls"
case "$CNI_COMMAND" in
ADD)
 test -e "$CNI_NETNS"
 printf '%%s' "$CNI_NETNS" > "$network_path"
 nsenter --net="$CNI_NETNS" ip link add veth0 type veth peer name "$host_veth" netns "$PPID"
 touch "$lease"
 if test "$scenario" = setup_failure; then
  printf '{"cniVersion":"0.3.1","code":42,"msg":"fixture ADD failure"}'
  exit 1
 fi
 printf '{"cniVersion":"0.3.1","interfaces":[{"name":"veth0","sandbox":"%%s"}],"ips":[{"version":"6","address":"2001:db8::2/128","interface":0}]}' "$CNI_NETNS"
 ;;
DEL)
 if test -f "$fail_del"; then
  printf '{"cniVersion":"0.3.1","code":42,"msg":"fixture DEL failure"}'
  exit 1
 fi
 test -z "$CNI_NETNS" || test "$CNI_NETNS" = "$(cat "$network_path")"
 if test -n "$CNI_NETNS" && nsenter --net="$CNI_NETNS" ip link show veth0 >/dev/null 2>&1; then
  nsenter --net="$CNI_NETNS" ip link del veth0
 fi
 rm -f "$lease"
 ;;
*) exit 15;;
esac
`, lease, networkPath, containerID, calls, deleteFailure, scenario, hostVeth)
			if scenario == "delete_failure" {
				write(deleteFailure, "")
			}
			write(filepath.Join(root, "fixture"), plugin)
			write(filepath.Join(root, "loopback"), `#!/bin/sh
if test "$CNI_COMMAND" = ADD; then
 printf '{"cniVersion":"0.3.1"}'
fi
`)
			write(filepath.Join(Cfg.CNI.ConfDir, "10-primary.conflist"), `{"cniVersion":"0.3.1","name":"primary","plugins":[{"type":"fixture","capabilities":{"io.kubernetes.cri.pod-annotations":true}}]}`)
			newMapper := func() *PortoshimRuntimeMapper {
				t.Helper()
				network, err := cni.New(cni.WithPluginConfDir(Cfg.CNI.ConfDir), cni.WithPluginDir([]string{root}), cni.WithInterfacePrefix(ifPrefixName))
				if err != nil {
					t.Fatal(err)
				}
				return &PortoshimRuntimeMapper{netPlugin: network}
			}
			pc := porto.NewMockPortoAPI(gomock.NewController(t))
			//nolint:sa1029
			baseCtx := context.WithValue(context.Background(), "portoClient", pc)
			//nolint:sa1029
			baseCtx = context.WithValue(baseCtx, "requestId", t.Name())
			ctx, cancel := context.WithCancel(baseCtx)
			defer cancel()
			startErr := &porto.PortoError{Code: pb.EError_ResourceNotAvailable, Message: "Memory guarantee overcommit"}
			createErr := &porto.PortoError{Code: pb.EError_InvalidValue, Message: "memory_limit: Should be at least 1048576"}
			outageErr := errors.New("portod unavailable")
			missingErr := &porto.PortoError{Code: pb.EError_ContainerDoesNotExist}
			id, portoid, rootPath, nsPath, labels := "", "", "", "", ""
			active, removing, stopConfirmed := false, false, false
			pc.EXPECT().DockerImageStatus(Cfg.Images.PauseImage, "").Return(&pb.TDockerImage{
				Config: &pb.TDockerImageConfig{Cmd: []string{"/pause"}},
			}, nil)
			pc.EXPECT().CreateFromSpec(gomock.Any(), gomock.Any(), false).DoAndReturn(func(spec *pb.TContainerSpec, volumes []*pb.TVolumeSpec, _ bool) error {
				portoid, rootPath = spec.GetName(), spec.GetRoot()
				id = removePortoPrefix(baseCtx, portoid)
				if !exists(rootPath) || len(volumes) != 1 || volumes[0].GetBackend() != "overlay" {
					t.Fatal("root directory and volume spec must precede CreateFromSpec")
				}
				if scenario == "create_failure" {
					return createErr
				}
				// Represents data in a mounted Porto volume. Local root cleanup
				// must not recursively erase it if an RPC reply is lost.
				write(filepath.Join(rootPath, "volume-data"), "keep until Porto destroys the volume")
				active = true
				var entries []string
				for _, label := range spec.GetLabels().GetMap() {
					entries = append(entries, label.GetKey()+":"+label.GetVal())
				}
				labels = strings.Join(entries, ";")
				write(containerID, id)
				if scenario == "create_reply_lost" {
					return outageErr
				}
				return nil
			})
			// No SetProperty expectation: startup must not persist net via an
			// extra Porto RPC. Nor may rollback read properties via RemovePodSandbox.
			if scenario != "create_failure" && scenario != "create_reply_lost" && scenario != "setup_failure" {
				pc.EXPECT().UpdateFromSpec(gomock.Any(), true).DoAndReturn(func(spec *pb.TContainerSpec, _ bool) error {
					if usesNetwork {
						data, err := os.ReadFile(networkPath)
						if err != nil {
							t.Fatal(err)
						}
						nsPath = string(data)
						if !exists(lease) || !exists(nsPath) || spec.GetNet().GetCfg()[0].GetArg()[0] != filepath.Base(nsPath) {
							t.Fatal("start must follow CNI ADD")
						}
					}
					if scenario == "container_gone" {
						active = false
						if err := os.Remove(filepath.Join(rootPath, "volume-data")); err != nil {
							t.Fatal(err)
						}
						return missingErr
					}
					if scenario == "success" {
						return nil
					}
					if scenario == "canceled_start" {
						cancel()
					}
					if scenario == "portod_outage" || scenario == "start_reply_lost" {
						return outageErr
					}
					return startErr
				})
			}
			pc.EXPECT().GetProperty(gomock.Any(), "net").DoAndReturn(func(name, _ string) (string, error) {
				if !removing || name != portoid {
					t.Fatal("startup rollback must not query Porto network metadata")
				}
				if !active {
					return "", &porto.PortoError{Code: pb.EError_ContainerDoesNotExist}
				}
				if nsPath != "" {
					return "netns " + filepath.Base(nsPath), nil
				}
				return "inherited", nil
			}).AnyTimes()
			// Return labels after CreateFromSpec populated them.
			pc.EXPECT().GetProperty(gomock.Any(), "labels").DoAndReturn(func(_, _ string) (string, error) { return labels, nil }).AnyTimes()
			pc.EXPECT().StopTimeout(gomock.Any(), time.Duration(0)).DoAndReturn(func(name string, _ time.Duration) error {
				if name != portoid || (!removing && scenario != "portod_outage" && scenario != "start_reply_lost") {
					t.Fatal("unexpected StopTimeout during startup rollback")
				}
				if scenario == "portod_outage" && !removing {
					return outageErr
				}
				stopConfirmed = true
				return nil
			}).AnyTimes()
			pc.EXPECT().Destroy(gomock.Any()).DoAndReturn(func(name string) error {
				if scenario == "create_failure" || (scenario == "create_reply_lost" && !removing) || name != portoid {
					t.Fatal("Destroy called without successful CreateFromSpec")
				}
				if scenario == "start_reply_lost" && !stopConfirmed {
					t.Fatal("lost Start reply requires stopping the task before rollback")
				}
				if exists(lease) {
					t.Fatal("Destroy must follow CNI DEL")
				}
				if data, err := os.ReadFile(networkPath); err == nil && exists(string(data)) {
					t.Fatal("Destroy must follow namespace removal")
				}
				if scenario == "container_gone" {
					return missingErr
				}
				if scenario == "portod_outage" && !removing {
					return outageErr
				}
				if err := os.Remove(filepath.Join(rootPath, "volume-data")); err != nil {
					t.Fatal("root contents removed before Porto volume", err)
				}
				active = false
				return nil
			}).AnyTimes()
			mode := v1.NamespaceMode_POD
			if scenario == "host_network" {
				mode = v1.NamespaceMode_NODE
			}
			req := &v1.RunPodSandboxRequest{Config: &v1.PodSandboxConfig{
				Metadata:    &v1.PodSandboxMetadata{Name: "rollback", Namespace: "fixture", Uid: "uid"},
				Annotations: map[string]string{"network": "fixture"},
				Linux: &v1.LinuxPodSandboxConfig{SecurityContext: &v1.LinuxSandboxSecurityContext{
					NamespaceOptions: &v1.NamespaceOption{Network: mode},
				}},
			}}
			resp, err := newMapper().RunPodSandbox(ctx, req)
			if data, readErr := os.ReadFile(networkPath); readErr == nil {
				nsPath = string(data)
				t.Cleanup(func() { _ = netns.LoadNetNS(nsPath).Remove() })
			}
			if scenario == "success" {
				if err != nil || resp.GetPodSandboxId() != id || !active || !exists(lease) || !exists(rootPath) {
					t.Fatalf("successful RunPodSandbox was rolled back: %v", err)
				}
			} else {
				if err == nil || resp != nil {
					t.Fatalf("failed RunPodSandbox returned success: %v", resp)
				}
				switch scenario {
				case "start_reply_lost":
					if !errors.Is(err, outageErr) || !stopConfirmed {
						t.Fatal("lost Start reply was not stopped", err)
					}
				case "container_gone":
					if !errors.Is(err, missingErr) {
						t.Fatal(err)
					}
				case "create_failure":
					if !errors.Is(err, createErr) {
						t.Fatal(err)
					}
				case "setup_failure":
					if !strings.Contains(err.Error(), "fixture ADD failure") {
						t.Fatal(err)
					}
				case "portod_outage", "create_reply_lost":
					if !errors.Is(err, outageErr) || !active || !exists(filepath.Join(rootPath, "volume-data")) {
						t.Fatalf("lost Porto reply must not cause recursive rootfs deletion: %v", err)
					}
				default:
					if !errors.Is(err, startErr) {
						t.Fatal(err)
					}
				}
				if scenario == "delete_failure" {
					if !strings.Contains(err.Error(), "fixture DEL failure") || !active || !exists(rootPath) || !exists(nsPath) || !exists(lease) {
						t.Fatalf("failed CNI DEL must preserve remaining resources: %v", err)
					}
				} else if scenario == "portod_outage" {
					if !exists(lease) || !exists(nsPath) || !strings.Contains(err.Error(), "stop uncertain pod sandbox") {
						t.Fatal("failed stop must retain the possibly running sandbox network", err)
					}
				} else if exists(lease) || (nsPath != "" && exists(nsPath)) {
					t.Fatal("network resources remain after failed RunPodSandbox")
				}
				if scenario != "portod_outage" && scenario != "create_reply_lost" && scenario != "delete_failure" && (active || exists(rootPath)) {
					t.Fatal("container/root resources remain after failed RunPodSandbox")
				}
			}
			beforeRemove, _ := os.ReadFile(calls)
			removing = true
			if scenario == "delete_failure" {
				if err := os.Remove(deleteFailure); err != nil {
					t.Fatal(err)
				}
			}
			// Kubelet can issue Remove even after local rollback. Both the first
			// and repeated call must succeed with a fresh mapper.
			for i := 0; i < 2; i++ {
				if _, err := newMapper().RemovePodSandbox(baseCtx, &v1.RemovePodSandboxRequest{PodSandboxId: id}); err != nil {
					t.Fatal("RemovePodSandbox after failed RunPodSandbox", err)
				}
			}
			if active || exists(rootPath) || exists(lease) || (nsPath != "" && exists(nsPath)) {
				t.Fatal("sandbox resources remain after cleanup")
			}
			if scenario != "success" && scenario != "portod_outage" && scenario != "delete_failure" {
				afterRemove, _ := os.ReadFile(calls)
				if string(beforeRemove) != string(afterRemove) {
					t.Fatal("Remove repeated CNI teardown after successful rollback")
				}
			}
			if usesNetwork && exec.Command("ip", "link", "show", hostVeth).Run() == nil {
				t.Fatal("host veth remains after cleanup")
			}
		})
	}
}
