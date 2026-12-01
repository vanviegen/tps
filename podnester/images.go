package podnester

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"path"
	"strings"
)

// Image names are the host's, shared by every owner, so the names an owner
// gives (build -t, tag, commit, import) go in a namespace of its own: "app:1"
// is localhost/<owner>/app:1 on the host, and loses the namespace again in
// every answer. A name an owner refers to is looked up in its namespace
// first, then on the host, so pulled images stay shared (and the layers of
// everything are stored once) while no owner can change what another's
// names mean. A Dockerfile's FROM and COPY --from are looked up likewise.

func (p *Proxy) imageNS() string { return "localhost/" + strings.ToLower(p.cfg.Owner) + "/" }

// image is the host's name for an image the owner refers to.
func (c *call) image(ref string) string {
	if ref == "" || isHexID(ref) || strings.HasPrefix(ref, "sha256:") || strings.Contains(ref, "@") {
		return ref
	}
	own := c.p.imageNS() + ref
	if c.p.up.call(c.ctx, "GET", "/images/"+own+"/json", nil, nil, nil) == nil {
		return own
	}
	return ref
}

// imageRoute passes a request on an image, by its host name.
func imageRoute(stream bool) func(c *call) error {
	return func(c *call) error {
		name := c.params["name"]
		c.path = "/images/" + c.image(name) + strings.TrimPrefix(c.path, "/images/"+name)
		c.stream = stream
		return c.pass()
	}
}

func imageTagRoute(c *call) error {
	c.query.Set("repo", c.p.imageNS()+c.query.Get("repo"))
	return imageRoute(false)(c)
}

// imagesGetRoute is GET /images/get?names=…: docker save of several.
func imagesGetRoute(c *call) error {
	for i, name := range c.query["names"] {
		c.query["names"][i] = c.image(name)
	}
	c.stream = true
	return c.pass()
}

// imageCreateRoute is POST /images/create: a pull names what the registry
// has, an import (fromSrc) what the owner says.
func imageCreateRoute(c *call) error {
	if repo := c.query.Get("repo"); c.query.Get("fromSrc") != "" && repo != "" {
		c.query.Set("repo", c.p.imageNS()+repo)
	}
	c.stream = true
	return c.pass()
}

// buildContext streams the build context on with its Dockerfile rewritten
// (see dockerfile). The context is a tar, gzipped or not.
func (c *call) buildContext() {
	dockerfile := c.query.Get("dockerfile")
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	dockerfile = path.Clean(dockerfile)
	body := bufio.NewReader(c.r.Body)
	pr, pw := io.Pipe()
	go func() {
		var in io.Reader = body
		if magic, _ := body.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
			zr, err := gzip.NewReader(body)
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			in = zr
		}
		tr, tw := tar.NewReader(in), tar.NewWriter(pw)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				pw.CloseWithError(tw.Close())
				return
			}
			var data io.Reader = tr
			if err == nil && path.Clean(hdr.Name) == dockerfile {
				var src []byte
				src, err = io.ReadAll(tr)
				src = c.dockerfile(src)
				data, hdr.Size = bytes.NewReader(src), int64(len(src))
			}
			if err == nil {
				err = tw.WriteHeader(hdr)
			}
			if err == nil {
				_, err = io.Copy(tw, data)
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
		}
	}()
	c.r.Body, c.r.ContentLength = pr, -1
	c.r.Header.Del("Content-Length")
}

// dockerfile points the images a Dockerfile builds on (FROM, COPY --from)
// at the owner's own where it has them. Stage names, and names made of
// build args, are left as they are.
func (c *call) dockerfile(src []byte) []byte {
	stages := map[string]bool{}
	ref := func(name string) string {
		if stages[strings.ToLower(name)] || strings.Contains(name, "$") {
			return name
		}
		return c.image(name)
	}
	lines := strings.Split(string(src), "\n")
	for i, line := range lines {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "FROM":
			j := 1
			for j < len(f)-1 && strings.HasPrefix(f[j], "--") {
				j++
			}
			f[j] = ref(f[j])
			if len(f) > j+2 && strings.EqualFold(f[j+1], "AS") {
				stages[strings.ToLower(f[j+2])] = true
			}
		case "COPY":
			for j := range f {
				if name, ok := strings.CutPrefix(f[j], "--from="); ok {
					f[j] = "--from=" + ref(name)
				}
			}
		default:
			continue
		}
		if joined := strings.Join(f, " "); joined != strings.Join(strings.Fields(line), " ") {
			lines[i] = joined
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// removeImages takes the owner's names off the host's images; an image goes
// with its last name. One built on another goes first, so whatever refuses
// is tried again until a pass gets rid of none (as in removeContainers).
func (p *Proxy) removeImages(ctx context.Context) error {
	var list []struct{ RepoTags []string }
	if err := p.up.call(ctx, "GET", "/images/json", nil, nil, &list); err != nil {
		return err
	}
	var tags []string
	for _, img := range list {
		for _, tag := range img.RepoTags {
			if strings.HasPrefix(tag, p.imageNS()) {
				tags = append(tags, tag)
			}
		}
	}
	for {
		var left []string
		var errs []error
		for _, tag := range tags {
			if err := p.up.call(ctx, "DELETE", "/images/"+tag, nil, nil, nil); err != nil && !isNotFound(err) {
				left, errs = append(left, tag), append(errs, err)
			}
		}
		if len(left) == 0 || len(left) == len(tags) {
			return errors.Join(errs...)
		}
		tags = left
	}
}
