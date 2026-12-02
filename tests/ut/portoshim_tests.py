import ipaddress
import json
import os
import re
import shlex
import subprocess
import tempfile
import time
from pathlib import Path

import grpc
import porto
import pytest

from infra.porto.plugins.portoshim.tests.ut import cri_api_pb2

CRICTL = ['crictl', '--runtime-endpoint', 'unix:///run/portoshim.sock']


def crictl(*args, parse_json=False):
    cmd = list(CRICTL) + list(args[:1])
    if parse_json:
        cmd += ['-o', 'json']
    cmd += list(args[1:])
    print("+ " + " ".join(cmd), flush=True)
    result = subprocess.run(cmd, timeout=60, capture_output=True)
    if result.returncode != 0:
        print("STDERR:\n" + result.stderr.decode(), flush=True)
        print("STDOUT:\n" + result.stdout.decode(), flush=True)
        raise subprocess.CalledProcessError(result.returncode, cmd, result.stdout, result.stderr)
    out = result.stdout.decode()
    if parse_json:
        return json.loads(out)
    return out


def write_json_file(data):
    f = tempfile.NamedTemporaryFile(mode='w', suffix='.json', delete=False)
    json.dump(data, f)
    f.close()
    return f.name


class TestVersion():
    def test_version(self):
        out = crictl('version')
        assert 'RuntimeName' in out or 'runtimeName' in out


class TestPodLifecycle():
    def test_pod_lifecycle(self):
        pod_config_path = write_json_file({
            "metadata": {
                "name": "test-pod",
                "namespace": "default",
                "uid": "test-uid-1",
            },
            "log_directory": "/tmp/pod-logs",
        })

        try:
            pod_id = crictl('runp', pod_config_path).strip()
            assert pod_id

            # Verify pod is listed
            pods = crictl('pods', parse_json=True)
            pod_ids = [p['id'] for p in pods.get('items', [])]
            assert pod_id in pod_ids

            # Stop and remove
            crictl('stopp', pod_id)
            crictl('rmp', pod_id)

            # Verify removed
            pods = crictl('pods', parse_json=True)
            pod_ids = [p['id'] for p in pods.get('items', [])]
            assert pod_id not in pod_ids
        finally:
            os.unlink(pod_config_path)


class TestContainerLifecycle():
    def test_container_lifecycle(self):
        pod_path = write_json_file({
            "metadata": {
                "name": "test-ct-pod",
                "namespace": "default",
                "uid": "test-uid-2",
            },
            "log_directory": "/tmp/ct-pod-logs",
        })
        ct_path = write_json_file({
            "metadata": {"name": "test-container"},
            "image": {"image": "registry.k8s.io/pause:3.9"},
            "command": ["/pause"],
            "log_path": "test-container.log",
        })

        try:
            pod_id = crictl('runp', pod_path).strip()
            ct_id = crictl('create', pod_id, ct_path, pod_path).strip()
            assert ct_id

            crictl('start', ct_id)

            # Verify running
            info = crictl('inspect', ct_id, parse_json=True)
            state = info.get('status', {}).get('state', '')
            assert state == 'CONTAINER_RUNNING'

            # Cleanup
            crictl('stop', ct_id)
            # TODO: Restore removal after ContainerStatus stops destroying dead containers.
            # crictl rm checks status first, so RemoveContainer sees a missing container.
            # crictl('rm', ct_id)
            crictl('stopp', pod_id)
            crictl('rmp', pod_id)
        finally:
            os.unlink(pod_path)
            os.unlink(ct_path)


class TestStaticPod():
    def test_static_pod_running(self):
        # Static pod manifest is deployed by conftest.py before kubelet starts.
        # Wait for kubelet to create the static pod via portoshim -> portod.
        found = False
        for _ in range(60):
            pods = crictl('pods', parse_json=True)
            for p in pods.get('items', []):
                if 'test-static-pod' in p.get('metadata', {}).get('name', ''):
                    if p.get('state') == 'SANDBOX_READY':
                        found = True
                        break
            if found:
                break
            time.sleep(1)

        assert found, "static pod 'test-static-pod' did not reach SANDBOX_READY state"

        # Verify container inside the static pod is running
        containers = crictl('ps', parse_json=True)
        running = False
        for c in containers.get('containers', []):
            if c.get('metadata', {}).get('name', '') == 'pause':
                if c.get('state') == 'CONTAINER_RUNNING':
                    running = True
                    break

        assert running, "container 'pause' in static pod is not running"


def remove_pod_sandbox(sandbox_id):
    # Call CRI directly: crictl rmp first resolves the ID via ListPodSandbox
    # and cannot exercise idempotent removal after rollback removed the sandbox.
    with grpc.insecure_channel('unix:///run/portoshim.sock') as channel:
        remove = channel.unary_unary(
            '/runtime.v1.RuntimeService/RemovePodSandbox',
            request_serializer=cri_api_pb2.RemovePodSandboxRequest.SerializeToString,
            response_deserializer=cri_api_pb2.RemovePodSandboxResponse.FromString,
        )
        remove(cri_api_pb2.RemovePodSandboxRequest(pod_sandbox_id=sandbox_id), timeout=10)


def porto_volume_paths():
    connection = porto.Connection(timeout=10)
    try:
        return {volume.path for volume in connection.ListVolumes()}
    finally:
        connection.Disconnect()


def sandbox_resources(ipam_dir):
    links = json.loads(subprocess.check_output(['ip', '-j', '-d', 'link', 'show'], text=True, timeout=10))
    leases = set()
    for path in ipam_dir.iterdir() if ipam_dir.exists() else []:
        try:
            ipaddress.ip_address(path.name)
        except ValueError:
            continue  # host-local lock and last_reserved_ip files are not leases.
        leases.add((path.name, path.read_text()))
    return {
        'namespaces': {path.name for path in Path('/var/run/netns').glob('cni-*')},
        'veths': {link['ifname'] for link in links if link.get('linkinfo', {}).get('info_kind') == 'veth'},
        'leases': leases,
        'roots': {str(path) for path in Path('/place/portoshim_volumes').glob('*')},
        'volumes': porto_volume_paths(),
    }


def wait_sandbox_cleanup(ipam_dir, before):
    deadline = time.monotonic() + 10
    while True:
        after = sandbox_resources(ipam_dir)
        if after == before:
            return
        if time.monotonic() >= deadline:
            assert after == before, "sandbox resources changed after rollback: before={!r}, after={!r}".format(
                before, after
            )
        time.sleep(0.1)


class TestFailedSandboxResources:
    @pytest.mark.parametrize('failure_stage', ['CreateFromSpec', 'UpdateFromSpec'])
    def test_failed_sandbox_resource_cleanup(self, failure_stage):
        # A disposable QEMU VM with real portod and ptp-l3yandex. Stopping
        # kubelet also proves rollback completes without its GC helping us.
        subprocess.run(['systemctl', 'stop', 'kubelet'], check=True, timeout=30)
        # SIGTERM makes portoshim GracefulStop wait for in-flight RPCs. Kubelet
        # stopping alone can leave a canceled static-pod RunPodSandbox rolling
        # back after the baseline snapshot.
        subprocess.run(['systemctl', 'restart', 'portoshim'], check=True, timeout=60)
        deadline = time.monotonic() + 30
        while True:
            probe = subprocess.run(CRICTL + ['--timeout', '3s', 'version'], capture_output=True, timeout=5)
            if probe.returncode == 0:
                break
            assert time.monotonic() < deadline, probe.stderr.decode()
            time.sleep(0.1)
        cni_path = Path('/etc/cni/net.d/10-ptp-l3yandex.conf')
        original_cni = cni_path.read_text()
        wrapper = Path('/opt/cni/bin/ptp-rollback-test')
        control_id = None
        pod_path = None
        try:
            cni_config = json.loads(original_cni)
            assert cni_config['type'] == 'ptp-l3yandex'
            assert cni_config['ipam']['type'] == 'host-local'
            ipam_dir = Path(cni_config['ipam']['dataDir']) / cni_config['name']
            with tempfile.TemporaryDirectory(prefix='sandbox-rollback-') as tmp:
                calls_path = Path(tmp) / 'cni-calls'
                # Record real ADD/DEL calls; forward unchanged stdin/environment
                # to the installed plugin. This proves which allocation stage ran.
                wrapper.write_text(
                    '#!/bin/sh\n'
                    'printf "%s %s %s\\n" "$CNI_COMMAND" "$CNI_CONTAINERID" "$CNI_NETNS" >> '
                    + shlex.quote(str(calls_path))
                    + '\nexec /opt/cni/bin/ptp-l3yandex\n'
                )
                wrapper.chmod(0o755)
                cni_config['type'] = wrapper.name
                cni_path.write_text(json.dumps(cni_config))
                before = sandbox_resources(ipam_dir)
                uid = 'resource-rollback-{}'.format(time.time_ns())
                config = {
                    'metadata': {'name': 'test-resource-rollback', 'namespace': 'default', 'uid': uid},
                    'log_directory': '/tmp/resource-rollback-logs',
                    'linux': {'security_context': {'namespace_options': {'network': 0}}},
                }
                pod_path = write_json_file(config)

                # Positive control verifies actual rootfs/network allocation and
                # complete removal in the same fixture used by both failures.
                control_id = crictl('runp', pod_path).strip()
                active = sandbox_resources(ipam_dir)
                for resource in before:
                    assert active[resource] - before[resource], (resource, before, active)
                crictl('stopp', control_id)
                remove_pod_sandbox(control_id)
                control_id = None
                wait_sandbox_cleanup(ipam_dir, before)

                if failure_stage == 'CreateFromSpec':
                    # Rejected while loading the create spec, before CNI ADD.
                    config['linux']['resources'] = {'memory_limit_in_bytes': 1}
                    expected_error = 'Should be at least'
                else:
                    # Sysctls are applied in UpdateFromSpec, after CNI ADD.
                    # This unsupported key is rejected at Start regardless of
                    # whether the VM kernel supports Porto memory guarantees.
                    config['linux']['sysctls'] = {'kernel.portoshim_rollback_test': '1'}
                    expected_error = 'Sysctl kernel.portoshim_rollback_test is not allowed'
                for attempt in range(2):
                    calls_path.write_text('')
                    config['metadata']['attempt'] = attempt
                    with open(pod_path, 'w') as f:
                        json.dump(config, f)
                    with pytest.raises(subprocess.CalledProcessError) as failure:
                        crictl('runp', pod_path)
                    error = failure.value.stderr.decode()
                    match = re.search(failure_stage + r' for pod (test-resource-rollback-[0-9a-f]{4}):', error)
                    assert match, error
                    failed_id = match.group(1)
                    assert expected_error in error, error
                    calls = [line.split() for line in calls_path.read_text().splitlines()]
                    if failure_stage == 'CreateFromSpec':
                        assert calls == [], calls
                    else:
                        assert [call[:2] for call in calls] == [['ADD', failed_id], ['DEL', failed_id]], calls
                        assert calls[0][2] == calls[1][2], calls
                        assert not Path(calls[0][2]).exists(), calls
                    # Check before asking CRI to remove anything: rollback alone
                    # must remove the root directory, Porto volume and network.
                    wait_sandbox_cleanup(ipam_dir, before)
                    pods = crictl('pods', parse_json=True).get('items', [])
                    assert not [pod for pod in pods if pod.get('metadata', {}).get('uid') == uid]
                    for _ in range(2):
                        remove_pod_sandbox(failed_id)
                    assert calls_path.read_text().splitlines() == [' '.join(call) for call in calls]
                    wait_sandbox_cleanup(ipam_dir, before)
        finally:
            try:
                if control_id:
                    crictl('stopp', control_id)
                    remove_pod_sandbox(control_id)
            finally:
                cni_path.write_text(original_cni)
                wrapper.unlink(missing_ok=True)
                if pod_path:
                    os.unlink(pod_path)
                subprocess.run(['systemctl', 'start', 'kubelet'], check=True, timeout=30)
