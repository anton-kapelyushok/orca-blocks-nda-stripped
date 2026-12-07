#!/usr/bin/env python3
import json
import os
import re
import shlex
import signal
import subprocess
import sys
import time
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
WORK_DIR = Path(os.environ.get("SYSBOX_FC_NBD_WORK_DIR", ".tmp/sysbox-firecracker-nbd"))
RESULTS_FILE = Path(os.environ.get("SYSBOX_FC_NBD_RESULTS_FILE", "docs/benchmarks/sysbox-firecracker-nbd-warm-results.txt"))
DATA_FILE = Path(os.environ.get("SYSBOX_FC_NBD_DATA_FILE", ".tmp/disk-bench/bench-256mib.dat"))
DISK_BENCH_BIN = Path(os.environ.get("SYSBOX_FC_NBD_DISK_BENCH_BIN", ".tmp/disk-bench/disk-bench-linux-amd64"))
NBD_SERVER_BIN = Path(os.environ.get("SYSBOX_FC_NBD_SERVER_BIN", ".tmp/disk-bench/local-nbd-file-server"))
FIRECRACKER_BIN = Path(os.environ.get("FIRECRACKER_BIN", "firecracker-assets/firecracker"))
FIRECRACKER_KERNEL = Path(os.environ.get("FIRECRACKER_KERNEL", "firecracker-assets/vmlinux"))
DOCKER_CMD = os.environ.get("DOCKER_CMD", "sudo docker")
SYSBOX_IMAGE = os.environ.get("SYSBOX_FC_NBD_IMAGE", "ubuntu:24.04")
NBD_DEVICE = os.environ.get("SYSBOX_FC_NBD_DEVICE", "/dev/nbd0")
NBD_ADDR = os.environ.get("SYSBOX_FC_NBD_ADDR", "127.0.0.1:10941")
NBD_EXPORT = os.environ.get("SYSBOX_FC_NBD_EXPORT", "bench")
SIZE_BYTES = int(os.environ.get("SYSBOX_FC_NBD_SIZE_BYTES", str(256 * 1024 * 1024)))
RANDOM_OPS = int(os.environ.get("SYSBOX_FC_NBD_RANDOM_OPS", "4096"))
SEQ_BLOCK_BYTES = int(os.environ.get("SYSBOX_FC_NBD_SEQ_BLOCK_BYTES", str(1024 * 1024)))
RANDOM_BLOCK_BYTES = int(os.environ.get("SYSBOX_FC_NBD_RANDOM_BLOCK_BYTES", "4096"))
MODES = [m.strip() for m in os.environ.get("SYSBOX_FC_NBD_MODES", "sequential,random").split(",") if m.strip()]
VCPU_COUNT = int(os.environ.get("VCPU_COUNT", "1"))
MEM_SIZE_MIB = int(os.environ.get("MEM_SIZE_MIB", "256"))
TIMEOUT_SECONDS = int(os.environ.get("SYSBOX_FC_NBD_TIMEOUT_SECONDS", "90"))


def q(value):
    return shlex.quote(str(value))


def now_ms():
    return time.time_ns() // 1_000_000


def run(cmd, check=True):
    print("$ %s" % cmd, flush=True)
    proc = subprocess.run(cmd, shell=True, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    if check and proc.returncode != 0:
        if proc.stdout:
            print(proc.stdout, end="" if proc.stdout.endswith("\n") else "\n")
        raise subprocess.CalledProcessError(proc.returncode, cmd, output=proc.stdout)
    return proc.stdout


def require(path, label):
    if not path.exists():
        raise RuntimeError("missing %s: %s" % (label, path))


def docker_args():
    return shlex.split(DOCKER_CMD)


def block_bytes(mode):
    return SEQ_BLOCK_BYTES if mode == "sequential" else RANDOM_BLOCK_BYTES


def bench_args(mode):
    return [
        "-kind", "sysbox-firecracker-nbd-%s" % mode,
        "-mode", mode,
        "-path", "/dev/vda",
        "-size-bytes", str(SIZE_BYTES),
        "-block-bytes", str(block_bytes(mode)),
        "-random-ops", str(RANDOM_OPS),
        "-io-depth", "1",
        "-print-start-marker",
    ]


def build_initramfs(run_dir):
    initramfs = run_dir / "disk-bench-initramfs.cpio.gz"
    root = Path(run("mktemp -d %s" % q(str(run_dir / "initramfs.XXXXXX"))).strip())
    try:
        run("install -m 0755 %s %s" % (q(DISK_BENCH_BIN), q(root / "init")))
        run("cd %s && find . -print0 | cpio --null -ov --format=newc 2>/dev/null | gzip -9 > %s" % (q(root), q(initramfs.resolve())))
    finally:
        run("rm -rf %s" % q(root), check=False)
    return initramfs


def wait_for_tcp(proc):
    host, port = NBD_ADDR.rsplit(":", 1)
    deadline = time.time() + 10
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError("NBD server exited early")
        out = run("timeout 1 bash -lc '</dev/tcp/%s/%s' >/dev/null 2>&1; echo $?" % (q(host), q(port)), check=False).strip()
        if out.endswith("0"):
            return
        time.sleep(0.1)
    raise TimeoutError("timed out waiting for NBD server")


def detach_nbd():
    run("sudo nbd-client -d %s" % q(NBD_DEVICE), check=False)


def start_nbd():
    detach_nbd()
    proc = subprocess.Popen(
        [
            str(NBD_SERVER_BIN),
            "-addr", NBD_ADDR,
            "-file", str(DATA_FILE),
            "-export", NBD_EXPORT,
            "-mode", "range",
            "-chunk-size", str(4 * 1024 * 1024),
        ],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        preexec_fn=os.setsid,
    )
    wait_for_tcp(proc)
    host, port = NBD_ADDR.rsplit(":", 1)
    run("sudo nbd-client %s %s %s -N %s" % (q(host), q(port), q(NBD_DEVICE), q(NBD_EXPORT)))
    run("sudo chmod a+rw %s /dev/kvm" % q(NBD_DEVICE), check=False)
    return proc


def stop_process(proc):
    if not proc or proc.poll() is not None:
        return
    try:
        os.killpg(os.getpgid(proc.pid), signal.SIGTERM)
    except Exception:
        proc.terminate()
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
        except Exception:
            proc.kill()
        proc.wait(timeout=5)


def write_config(mode, run_dir, initramfs):
    rel_run = run_dir.resolve().relative_to(ROOT)
    config_path = run_dir / "firecracker.json"
    config = {
        "boot-source": {
            "kernel_image_path": "/work/%s" % FIRECRACKER_KERNEL,
            "initrd_path": "/work/%s" % initramfs.resolve().relative_to(ROOT),
            "boot_args": "console=ttyS0 reboot=k panic=1 pci=off init=/init " + " ".join(bench_args(mode)),
        },
        "drives": [{
            "drive_id": "bench",
            "path_on_host": NBD_DEVICE,
            "is_root_device": False,
            "is_read_only": True,
        }],
        "machine-config": {
            "vcpu_count": VCPU_COUNT,
            "mem_size_mib": MEM_SIZE_MIB,
            "track_dirty_pages": False,
        },
        "logger": {
            "log_path": "/work/%s/firecracker.log" % rel_run,
            "level": "Info",
            "show_level": True,
            "show_log_origin": True,
        },
    }
    config_path.write_text(json.dumps(config, indent=2), encoding="utf-8")
    return config_path


def extract_result(text):
    match = re.search(r"DISK_BENCH_RESULT=(\{[^\r\n]*\})", text)
    if not match:
        raise RuntimeError("DISK_BENCH_RESULT marker not found")
    return json.loads(match.group(1))


def measure_mode(mode):
    run_dir = Path(run("mktemp -d %s" % q(str(WORK_DIR / ("run-%s.XXXXXX" % mode)))).strip())
    serial_log = run_dir / "serial.log"
    stdout_log = run_dir / "docker.stdout"
    initramfs = build_initramfs(run_dir)
    config_path = write_config(mode, run_dir, initramfs)
    name = "orca-sysbox-fc-nbd-%s-%d" % (mode, int(time.time() * 1000))
    rel_run = run_dir.resolve().relative_to(ROOT)
    rel_config = config_path.resolve().relative_to(ROOT)
    marker_path = run_dir / "markers.jsonl"
    command = (
        "cd /work || exit 1; "
        "markers=/work/%s/markers.jsonl && "
        "serial=/work/%s/serial.log && "
        "stderr=/work/%s/firecracker.stderr && "
        "marker() { printf '{\"name\":\"%%s\",\"time_ns\":%%s}\\n' \"$1\" \"$(date +%%s%%N)\" >> \"$markers\"; } && "
        "marker firecracker_process_start; "
        "/work/%s --api-sock /work/%s/firecracker.sock --config-file /work/%s > \"$serial\" 2>> \"$stderr\" & "
        "fc_pid=$!; "
        "marker firecracker_process_started; "
        "wait \"$fc_pid\"; rc=$?; "
        "marker firecracker_process_exit; "
        "exit \"$rc\""
        % (rel_run, rel_run, rel_run, FIRECRACKER_BIN, rel_run, rel_config)
    )

    create_cmd = docker_args() + [
        "create",
        "--name", name,
        "--runtime=sysbox-runc",
        "--device", "/dev/kvm",
        "--device", NBD_DEVICE,
        "-v", "%s:/work" % ROOT,
        "-w", "/work",
        SYSBOX_IMAGE,
        "sh", "-lc", command,
    ]
    create_start = now_ms()
    create_out = subprocess.run(create_cmd, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, check=False)
    create_ms = now_ms() - create_start
    if create_out.returncode != 0:
        raise RuntimeError("docker create failed:\n%s" % create_out.stdout)

    start_cmd = docker_args() + ["start", name]
    start_origin = now_ms()
    start_origin_ns = time.time_ns()
    start_proc = subprocess.run(start_cmd, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, check=False)
    docker_start_ms = now_ms() - start_origin
    if start_proc.returncode != 0:
        raise RuntimeError("docker start failed:\n%s" % start_proc.stdout)

    benchmark_start_ms = None
    result_ms = None
    output = ""
    result_pattern = re.compile(r"DISK_BENCH_RESULT=(\{[^\r\n]*\})")
    deadline = time.time() + TIMEOUT_SECONDS
    while time.time() < deadline:
        if serial_log.exists():
            output = serial_log.read_text(errors="replace")
        if benchmark_start_ms is None and "DISK_BENCH_START=" in output:
            benchmark_start_ms = now_ms() - start_origin
        if result_pattern.search(output):
            result_ms = now_ms() - start_origin
            break
        time.sleep(0.025)
    if result_ms is None:
        run("%s logs %s > %s 2>&1 || true" % (DOCKER_CMD, q(name), q(stdout_log)), check=False)
        raise TimeoutError("timed out waiting for result; serial_log=%s" % serial_log)

    forced_stop = False
    try:
        wait_cmd = docker_args() + ["wait", name]
        wait_proc = subprocess.run(wait_cmd, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=10, check=False)
        forced_stop = wait_proc.returncode != 0
    except subprocess.TimeoutExpired:
        forced_stop = True
    all_complete_ms = now_ms() - start_origin
    run("%s logs %s > %s 2>&1 || true" % (DOCKER_CMD, q(name), q(stdout_log)), check=False)
    if forced_stop:
        subprocess.run(docker_args() + ["rm", "-f", name], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    else:
        subprocess.run(docker_args() + ["rm", name], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)

    output = serial_log.read_text(errors="replace")
    result = extract_result(output)
    firecracker_process_start_ms = None
    firecracker_process_started_ms = None
    firecracker_process_exit_ms = None
    if marker_path.exists():
        for line in marker_path.read_text(errors="replace").splitlines():
            try:
                marker = json.loads(line)
            except json.JSONDecodeError:
                continue
            elapsed_ms = int((int(marker.get("time_ns", 0)) - start_origin_ns) / 1_000_000)
            if marker.get("name") == "firecracker_process_start":
                firecracker_process_start_ms = elapsed_ms
            elif marker.get("name") == "firecracker_process_started":
                firecracker_process_started_ms = elapsed_ms
            elif marker.get("name") == "firecracker_process_exit":
                firecracker_process_exit_ms = elapsed_ms
    result.update({
        "runtime": "sysbox-firecracker",
        "target": "nbd",
        "mode": mode,
        "docker_create_ms": create_ms,
        "docker_start_wall_ms": docker_start_ms,
        "firecracker_process_start_wall_ms": firecracker_process_start_ms,
        "firecracker_process_started_wall_ms": firecracker_process_started_ms,
        "vm_start_to_benchmark_start_ms": None if firecracker_process_start_ms is None or benchmark_start_ms is None else benchmark_start_ms - firecracker_process_start_ms,
        "benchmark_start_wall_ms": benchmark_start_ms,
        "benchmark_result_wall_ms": result_ms,
        "firecracker_process_exit_wall_ms": firecracker_process_exit_ms,
        "all_complete_wall_ms": all_complete_ms,
        "forced_stop": forced_stop,
        "serial_log": str(serial_log),
        "work_dir": str(run_dir),
    })
    return result


def write_results(rows):
    RESULTS_FILE.parent.mkdir(parents=True, exist_ok=True)
    lines = [
        "Sysbox Firecracker NBD Warm Results",
        "date=%s" % time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "image=%s" % SYSBOX_IMAGE,
        "data_file=%s" % DATA_FILE,
        "nbd_device=%s" % NBD_DEVICE,
        "size_bytes=%d" % SIZE_BYTES,
        "random_ops=%d" % RANDOM_OPS,
        "seq_block_bytes=%d" % SEQ_BLOCK_BYTES,
        "random_block_bytes=%d" % RANDOM_BLOCK_BYTES,
        "vcpus=%d memory_mib=%d" % (VCPU_COUNT, MEM_SIZE_MIB),
        "",
        "mode\tmb_per_sec\tiops\tduration_ms\tdocker_create_ms\tdocker_start_wall_ms\tfirecracker_process_start_wall_ms\tfirecracker_process_started_wall_ms\tvm_start_to_benchmark_start_ms\tbenchmark_start_wall_ms\tbenchmark_result_wall_ms\tfirecracker_process_exit_wall_ms\tall_complete_wall_ms\tforced_stop",
    ]
    for row in rows:
        lines.append(
            "%(mode)s\t%(mb_per_sec)s\t%(iops)s\t%(duration_ms)s\t%(docker_create_ms)s\t%(docker_start_wall_ms)s\t%(firecracker_process_start_wall_ms)s\t%(firecracker_process_started_wall_ms)s\t%(vm_start_to_benchmark_start_ms)s\t%(benchmark_start_wall_ms)s\t%(benchmark_result_wall_ms)s\t%(firecracker_process_exit_wall_ms)s\t%(all_complete_wall_ms)s\t%(forced_stop)s" % row
        )
    RESULTS_FILE.write_text("\n".join(lines) + "\n", encoding="utf-8")
    print("wrote %s" % RESULTS_FILE, flush=True)


def main():
    os.chdir(ROOT)
    WORK_DIR.mkdir(parents=True, exist_ok=True)
    require(DATA_FILE, "data file")
    require(DISK_BENCH_BIN, "disk-bench binary")
    require(NBD_SERVER_BIN, "NBD server binary")
    require(FIRECRACKER_BIN, "Firecracker binary")
    require(FIRECRACKER_KERNEL, "Firecracker kernel")
    run("%s pull %s" % (DOCKER_CMD, q(SYSBOX_IMAGE)))
    nbd_proc = start_nbd()
    rows = []
    try:
        for mode in MODES:
            row = measure_mode(mode)
            rows.append(row)
            print(json.dumps(row, sort_keys=True), flush=True)
    finally:
        detach_nbd()
        stop_process(nbd_proc)
    write_results(rows)


if __name__ == "__main__":
    try:
        main()
    except Exception as err:
        print("error: %s" % err, file=sys.stderr)
        sys.exit(1)
