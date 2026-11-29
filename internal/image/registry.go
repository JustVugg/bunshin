package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The base system is Debian's official image, taken straight from the registry: a token,
// the list of platforms, the manifest for this one, then its single layer, which is a
// gzip-compressed archive of the root filesystem.
const (
	registryAuth = "https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/debian:pull"
	registryBase = "https://registry-1.docker.io/v2/library/debian"
	debianTag    = "trixie-slim"
)

func getJSON(ctx context.Context, client *http.Client, url, token, accept string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// FetchDebian downloads the Debian base root filesystem to path, unless it is already
// there. The download is checked against the digest the registry announces.
func FetchDebian(ctx context.Context, path string, log func(string)) error {
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		log("using the base system downloaded before: " + path)
		return nil
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	var auth struct {
		Token string `json:"token"`
	}
	if err := getJSON(ctx, client, registryAuth, "", "", &auth); err != nil {
		return fmt.Errorf("cannot reach the image registry: %w", err)
	}
	const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
		"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
	var index struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				Architecture string `json:"architecture"`
				OS           string `json:"os"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := getJSON(ctx, client, registryBase+"/manifests/"+debianTag, auth.Token, manifestTypes, &index); err != nil {
		return err
	}
	digest := ""
	for _, m := range index.Manifests {
		if m.Platform.OS == "linux" && m.Platform.Architecture == "amd64" {
			digest = m.Digest
			break
		}
	}
	if digest == "" {
		return errors.New("the registry lists no linux/amd64 Debian image")
	}
	var manifest struct {
		Layers []struct {
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"layers"`
	}
	if err := getJSON(ctx, client, registryBase+"/manifests/"+digest, auth.Token, manifestTypes, &manifest); err != nil {
		return err
	}
	if len(manifest.Layers) != 1 {
		return fmt.Errorf("expected a single layer in the Debian image, found %d", len(manifest.Layers))
	}
	layer := manifest.Layers[0]
	log(fmt.Sprintf("downloading %s (%d MB)", debianTag, layer.Size>>20))
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, registryBase+"/blobs/"+layer.Digest, nil)
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading the base system: %s", resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.Create(path + ".part")
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, sum), resp.Body)
	tmp.Close()
	if err == nil && "sha256:"+hex.EncodeToString(sum.Sum(nil)) != strings.ToLower(layer.Digest) {
		err = errors.New("the downloaded base system does not match its digest")
	}
	if err != nil {
		os.Remove(path + ".part")
		return err
	}
	return os.Rename(path+".part", path)
}
