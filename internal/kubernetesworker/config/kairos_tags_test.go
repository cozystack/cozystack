package config

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/cozystack/cozystack/internal/kubernetesworker/rendertest"
	"sigs.k8s.io/yaml"
)

// images/kairos-worker-<minor>.tag names the platform's Kairos worker disk for
// that Kubernetes minor. Every minor the chart offers Kairos pools needs one,
// and nothing else may carry a stale one. Next to each disk the OS image it is
// made from is published as kairos-worker-base-<minor>, for operators to build
// their own worker images FROM.

const kairosImages = "../../../packages/apps/kubernetes-nodes/images/"

// kairosMinors are the chart's minors from the Kairos minimum on, ascending.
func kairosMinors(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/files/versions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var versions map[string]string
	if err = yaml.Unmarshal(raw, &versions); err != nil {
		t.Fatal(err)
	}
	var defaults kairosDefaults
	if err = json.Unmarshal(kairosJSON, &defaults); err != nil {
		t.Fatal(err)
	}
	var minors []string
	for minor := range versions {
		if minorAtLeast(minor, defaults.MinimumKubernetesMinor) {
			minors = append(minors, minor)
		}
	}
	sort.Slice(minors, func(i, j int) bool {
		a, _ := strconv.Atoi(strings.TrimPrefix(minors[i], "v1."))
		b, _ := strconv.Atoi(strings.TrimPrefix(minors[j], "v1."))
		return a < b
	})
	if len(minors) == 0 {
		t.Fatal("the chart offers no minor to Kairos pools")
	}
	return minors
}

func readTag(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(kairosImages + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestEveryKairosMinorHasADiskPinnedByDigest(t *testing.T) {
	for _, minor := range kairosMinors(t) {
		ref := readTag(t, "kairos-worker-"+minor+".tag")
		if !regexp.MustCompile(`/kairos-worker-` + regexp.QuoteMeta(minor) + `:[^@\s]+@sha256:[0-9a-f]{64}$`).MatchString(ref) {
			t.Errorf("kairos-worker-%s.tag does not pin the disk by digest: %s", minor, ref)
		}
	}
}

// The OS image ref is bare until the first build that publishes it stamps its
// digest; the chart does not read it, so a bare ref breaks no render. Once it
// is pinned it must come from the same build as the disk, which is what makes
// it the image the disk was made from: the two carry the same tag.
func TestEveryKairosMinorHasItsOSImageNextToItsDisk(t *testing.T) {
	for _, minor := range kairosMinors(t) {
		ref := readTag(t, "kairos-worker-base-"+minor+".tag")
		match := regexp.MustCompile(`/kairos-worker-base-` + regexp.QuoteMeta(minor) + `:([^@\s]+)(@sha256:[0-9a-f]{64})?$`).FindStringSubmatch(ref)
		if match == nil {
			t.Errorf("kairos-worker-base-%s.tag does not name the OS image: %s", minor, ref)
			continue
		}
		if disk := readTag(t, "kairos-worker-"+minor+".tag"); match[2] != "" && !strings.Contains(disk, "/kairos-worker-"+minor+":"+match[1]+"@") {
			t.Errorf("kairos-worker-base-%s.tag is pinned from tag %s, the disk from another build: %s", minor, match[1], disk)
		}
	}
}

func TestNoKairosImageIsPinnedForAMinorThePoolsNoLongerOffer(t *testing.T) {
	offered := map[string]bool{}
	for _, minor := range kairosMinors(t) {
		offered[minor] = true
	}
	tags, err := filepath.Glob(kairosImages + "kairos-worker-*.tag")
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range tags {
		minor := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(filepath.Base(tag), "kairos-worker-"), "base-"), ".tag")
		if !offered[minor] {
			t.Errorf("%s pins an image for a minor Kairos pools do not support", filepath.Base(tag))
		}
	}
}

func TestTheReleaseToolingEnumeratesTheKairosOSImages(t *testing.T) {
	rendertest.Require(t, "sh")
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `. hack/lib/image-refs.sh && image_ref_files "$1"`, "sh", filepath.Join(root, "packages"))
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		listed[line] = true
	}
	for _, minor := range kairosMinors(t) {
		if want := filepath.Join(root, "packages/apps/kubernetes-nodes/images/kairos-worker-base-"+minor+".tag"); !listed[want] {
			t.Errorf("image_ref_files does not list kairos-worker-base-%s.tag", minor)
		}
	}
}

func TestKairosPoolsStartAtKubernetes135(t *testing.T) {
	if minors := kairosMinors(t); minors[0] != "v1.35" {
		t.Fatalf("the first Kairos minor is %s", minors[0])
	}
}
