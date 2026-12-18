#!/bin/sh
# Checks the NVIDIA layer of a worker image from inside it. With the argument
# `licensed` it checks the vGPU license the licensed target adds instead.
set -eux

if [ "${1:-}" = licensed ]; then
  test -s /etc/nvidia/ClientConfigToken/client_configuration_token.tok
  grep -qx 'FeatureType=[0-9]*' /etc/nvidia/gridd.conf
  systemctl is-enabled nvidia-gridd.service
  exit 0
fi

kr=$(ls /usr/lib/modules)
test "$(echo "$kr" | wc -w)" -eq 1
for m in nvidia nvidia-uvm nvidia-modeset nvidia-drm; do
  modinfo -F vermagic "/usr/lib/modules/${kr}/updates/${m}.ko" | grep -q "^${kr} "
done
modprobe --dry-run --set-version "${kr}" nvidia-uvm

# Every NVIDIA program and the libraries the CDI spec hands to containers
# resolve through the glibc loader the binaries name as their interpreter.
test -x /lib64/ld-linux-x86-64.so.2
for f in /usr/bin/nvidia-smi /usr/bin/nvidia-persistenced /usr/bin/nvidia-modprobe \
         /usr/bin/nvidia-ctk /usr/bin/nvidia-cdi-hook /usr/bin/nvidia-container-runtime \
         /usr/libc/lib/libcuda.so.1 /usr/libc/lib/libnvidia-ml.so.1; do
  deps=$(LD_LIBRARY_PATH=/usr/lib/nvidia/gridd /lib64/ld-linux-x86-64.so.2 --list "$f")
  if printf '%s\n' "$deps" | grep 'not found'; then exit 1; fi
done
/usr/bin/nvidia-ctk --version
# nvidia-ctk finds the driver libraries through the ld.so cache.
ldconfig -p | grep -q 'libcuda.so.1 .*/usr/libc/lib/libcuda.so.1'
ldconfig -p | grep -q 'libnvidia-ml.so.1 .*/usr/libc/lib/libnvidia-ml.so.1'
for p in /sbin/ldconfig /usr/sbin/ldconfig; do "$p" --version | grep -qi glibc; done
# Hadron releases point /sbin at different directories; a real directory the
# layer put in place of one of those links would hide modprobe.
test -x /sbin/modprobe
command -v systemctl
ls /usr/lib/firmware/nvidia/*/gsp_*.bin

systemctl is-enabled nvidia-driver.service nvidia-persistenced.service kubelet.service containerd.service
if [ -e /usr/lib/systemd/system/nvidia-gridd.service ]; then systemctl is-enabled nvidia-gridd.service; fi
# A worker without a GPU must still start kubelet: the driver unit only
# orders itself before kubelet, skips itself without an NVIDIA device, and
# kubelet requires nothing NVIDIA.
grep -qx 'Before=kubelet.service' /usr/lib/systemd/system/nvidia-driver.service
for u in /usr/lib/systemd/system/nvidia-driver.service /usr/lib/systemd/system/nvidia-persistenced.service \
         /usr/lib/systemd/system/nvidia-gridd.service.d/10-kairos.conf; do
  grep -q '^ExecCondition=' "$u"
done
# The daemons need the device nodes the driver unit creates; a condition on
# a node path is evaluated before they exist and skips the daemon for good.
for u in /usr/lib/systemd/system/nvidia-persistenced.service /usr/lib/systemd/system/nvidia-gridd.service.d/10-kairos.conf; do
  grep -qx 'Requires=nvidia-driver.service' "$u"
  if grep -q '^ConditionPathExists=/dev/' "$u"; then exit 1; fi
done
grep -qx 'ExecStart=/usr/bin/nvidia-smi -L' /usr/lib/systemd/system/nvidia-driver.service
grep -qx 'ExecStart=/usr/bin/nvidia-modprobe -u -c 0' /usr/lib/systemd/system/nvidia-driver.service
if grep -rqs nvidia /usr/lib/systemd/system/kubelet.service /usr/lib/systemd/system/kubelet.service.d \
     /etc/systemd/system/kubelet.service.d; then
  exit 1
fi

r=$(mktemp -d)
mkdir -p "$r/usr/local/bin" "$r/var/lib"
systemd-tmpfiles --create --root="$r" /usr/lib/tmpfiles.d/nvidia.conf
test "$(readlink "$r/usr/local/bin/nvidia-ctk")" = /usr/bin/nvidia-ctk
test "$(readlink "$r/usr/local/bin/nvidia-cdi-hook")" = /usr/bin/nvidia-cdi-hook
test -d "$r/var/lib/nvidia"
rm -rf "$r"

grep -qx 'blacklist nouveau' /etc/modprobe.d/nvidia.conf

# gpu-operator runs its own pods under the RuntimeClass nvidia, so containerd
# needs that runtime; it injects the driver from the CDI spec the driver unit
# writes at boot.
cfg=$(containerd --config /etc/containerd/config.toml config dump)
printf '%s\n' "$cfg" | grep -q "runtimes.nvidia.options\]"
printf '%s\n' "$cfg" | grep -q "BinaryName = '/usr/bin/nvidia-container-runtime'"
grep -qx 'mode = "cdi"' /etc/nvidia-container-runtime/config.toml
grep -q '^ExecStart=/usr/bin/nvidia-ctk cdi generate --output=/var/run/cdi/nvidia.yaml$' \
  /usr/lib/systemd/system/nvidia-driver.service
if ls /etc/nvidia/ClientConfigToken/*.tok 2>/dev/null; then exit 1; fi
