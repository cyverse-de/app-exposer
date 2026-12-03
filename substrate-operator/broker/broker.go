// Package broker is the data broker: the only way an analysis's transfers
// container reaches the Data Store. The egress gateway adds the actor's JWT
// to each request; the broker maps the actor to its analysis and allows only
// that analysis's inputs to be read and its output folder to be written, as
// the analysis's owner.
package broker

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/substrate-operator/brokerapi"
	"github.com/cyverse-de/app-exposer/substrate-operator/datastore"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
)

var log = common.Log

// Broker serves the data broker.
type Broker struct {
	auth  *Auth
	cache *state.Cache
	store datastore.Store
}

// New returns a broker that authenticates actors with auth, finds their
// analyses in cache, and reaches the Data Store through s.
func New(auth *Auth, cache *state.Cache, s datastore.Store) *Broker {
	return &Broker{auth: auth, cache: cache, store: s}
}

// Register adds the broker's routes to g.
func (b *Broker) Register(g *echo.Group) {
	g.Use(b.authenticate)
	g.GET(brokerapi.RouteManifest, b.manifest)
	g.GET(brokerapi.RouteInputs, b.input)
	g.PUT(brokerapi.RouteOutputs, b.output)
}

func (b *Broker) manifest(c echo.Context) error {
	rec := record(c)
	m := brokerapi.Manifest{Inputs: []brokerapi.Input{}, Excludes: rec.Data.Excludes}
	for _, in := range rec.Data.Inputs {
		if !strings.HasSuffix(in, "/") {
			m.Inputs = append(m.Inputs, brokerapi.Input{Path: in, Dest: path.Base(in)})
			continue
		}
		folder := strings.TrimSuffix(in, "/")
		files, err := b.walk(c, rec.Username, folder)
		if err != nil {
			return b.storeError(c, err, "listing input folder "+folder)
		}
		for _, f := range files {
			m.Inputs = append(m.Inputs, brokerapi.Input{Path: f, Dest: path.Join(path.Base(folder), strings.TrimPrefix(f, folder+"/"))})
		}
	}
	if m.Excludes == nil {
		m.Excludes = []string{}
	}
	return c.JSON(http.StatusOK, m)
}

// walk lists every file under folder.
func (b *Broker) walk(c echo.Context, user, folder string) ([]string, error) {
	entries, err := b.store.List(c.Request().Context(), user, folder)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if !e.Dir {
			files = append(files, e.Path)
			continue
		}
		sub, err := b.walk(c, user, e.Path)
		if err != nil {
			return nil, err
		}
		files = append(files, sub...)
	}
	return files, nil
}

func (b *Broker) input(c echo.Context) error {
	rec := record(c)
	p := path.Clean(c.QueryParam(brokerapi.PathParam))
	if !isInput(rec.Data.Inputs, p) {
		log.Warnf("analysis %s asked for %q, which isn't one of its inputs", rec.AnalysisID, p)
		return echo.NewHTTPError(http.StatusForbidden, "not an input of this analysis")
	}
	body, err := b.store.Download(c.Request().Context(), rec.Username, p)
	if err != nil {
		return b.storeError(c, err, "downloading "+p)
	}
	defer func() {
		if err := body.Close(); err != nil {
			log.Debugf("closing the download of %s: %v", p, err)
		}
	}()
	return c.Stream(http.StatusOK, "application/octet-stream", body)
}

// isInput reports whether p, a cleaned path, is an input file or lies under
// an input folder.
func isInput(inputs []string, p string) bool {
	for _, in := range inputs {
		if in == p || (strings.HasSuffix(in, "/") && strings.HasPrefix(p, in)) {
			return true
		}
	}
	return false
}

func (b *Broker) output(c echo.Context) error {
	rec := record(c)
	rel := c.QueryParam(brokerapi.PathParam)
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return echo.NewHTTPError(http.StatusBadRequest, "the output path must be relative and stay inside the output folder")
	}
	if rec.Data.OutputDir == "" {
		return echo.NewHTTPError(http.StatusConflict, "this analysis has no output folder")
	}
	dest := path.Join(rec.Data.OutputDir, clean)
	if err := b.store.Upload(c.Request().Context(), rec.Username, dest, c.Request().Body, rec.Data.FileMetadata); err != nil {
		return b.storeError(c, err, "uploading "+dest)
	}
	return c.NoContent(http.StatusNoContent)
}

func (b *Broker) storeError(c echo.Context, err error, doing string) error {
	var nf *datastore.NotFoundError
	if errors.As(err, &nf) {
		return echo.NewHTTPError(http.StatusNotFound, nf.Error())
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return echo.NewHTTPError(http.StatusBadRequest, "the request body ended early")
	}
	log.Errorf("data broker failed %s for analysis %s; terrain may be down or rejecting the operator's DE JWTs: %v", doing, record(c).AnalysisID, err)
	return echo.NewHTTPError(http.StatusBadGateway, "the Data Store request failed; see operator logs")
}

const recordKey = "broker.record"

func record(c echo.Context) *store.Record {
	return c.Get(recordKey).(*store.Record)
}
