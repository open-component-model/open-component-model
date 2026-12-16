package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// provSuffix is appended to the location of a chart to address its provenance file.
const provSuffix = ".prov"

// errNoRemoteProvenance marks that the repository did not serve a provenance file, as
// opposed to a failure to store one it did serve.
var errNoRemoteProvenance = errors.New("no provenance file in repository")

// errLocalWrite marks a failure of the local file a download is written to, so that it is
// not mistaken for the remote side not having the file.
var errLocalWrite = errors.New("writing the downloaded file failed")

// localFile tags the write errors of the file a download is stored in.
type localFile struct {
	io.Writer
}

func (l localFile) Write(p []byte) (int, error) {
	n, err := l.Writer.Write(p)
	if err != nil {
		return n, fmt.Errorf("%w: %w", errLocalWrite, err)
	}
	return n, nil
}

// httpGetter fetches the files of one HTTP/S Helm repository.
type httpGetter struct {
	client *http.Client
	// username and password are sent as HTTP Basic Auth to the scheme and host of baseURL
	// only, so that a chart the index places on another host is fetched without them.
	username, password string
	baseURL            string
}

// get writes the content at href to w.
func (g *httpGetter) get(ctx context.Context, href string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, href, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/gzip,application/octet-stream")
	if g.username != "" && g.password != "" && sameHost(g.baseURL, href) {
		req.SetBasicAuth(g.username, g.password)
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return ocmhttp.RedactError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch %s : %s", ocmhttp.RedactURL(href), resp.Status)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// download stores the chart at href in dir under the file name of the URL and returns its
// path. With withProv, the provenance file is stored next to it if the repository has one.
func (g *httpGetter) download(ctx context.Context, href, dir string, withProv bool) (string, error) {
	u, err := url.Parse(href)
	if err != nil {
		return "", fmt.Errorf("invalid chart URL: %w", ocmhttp.RedactError(err))
	}
	name := path.Base(u.Path)
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("chart URL %q does not name a chart file", ocmhttp.RedactURL(href))
	}

	target := filepath.Join(dir, name)
	if err := writeFile(target, func(w io.Writer) error { return g.get(ctx, href, w) }); err != nil {
		return "", err
	}
	if withProv {
		// Most charts are not signed, so a provenance file the repository does not have is
		// not an error. Failing to store one it does have is: the chart would be returned
		// unverified.
		err := writeFile(target+provSuffix, func(w io.Writer) error {
			err := g.get(ctx, href+provSuffix, localFile{w})
			if err == nil || errors.Is(err, errLocalWrite) {
				return err
			}
			return fmt.Errorf("%w: %w", errNoRemoteProvenance, err)
		})
		switch {
		case errors.Is(err, errNoRemoteProvenance):
			slog.DebugContext(ctx, "no provenance file downloaded for helm chart", "url", ocmhttp.RedactURL(href), "error", err)
		case err != nil:
			return "", fmt.Errorf("error storing provenance file of chart %q: %w", ocmhttp.RedactURL(href), err)
		}
	}
	return target, nil
}

// writeFile creates the file at target with what write produces. Nothing is left behind
// when write fails.
func writeFile(target string, write func(io.Writer) error) (err error) {
	file, err := os.Create(target)
	if err != nil {
		return err
	}
	defer func() {
		if err = errors.Join(err, file.Close()); err != nil {
			err = errors.Join(err, os.Remove(target))
		}
	}()
	return write(file)
}

// sameHost reports whether two URLs share the same scheme and host (including port).
func sameHost(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	return ua.Scheme == ub.Scheme && ua.Host == ub.Host
}
