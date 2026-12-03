// Command vice-transfers is the transfers container in substrate-operator's
// analyses. It serves the file-transfer sidecar protocol to the operator and
// moves files between the working directory and the Data Store through the
// data broker, holding no Data Store credential: the egress gateway adds the
// actor's JWT to each broker request.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/filetransfer"
)

var log = common.Log

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var (
		port            int
		brokerURL       string
		dir             string
		uid             int
		transferTimeout time.Duration
		downloadOnStart bool
	)
	flag.IntVar(&port, "listen-port", filetransfer.Port, "Port for the file-transfer protocol")
	flag.StringVar(&brokerURL, "broker-url", "", "Base URL of the data broker")
	flag.StringVar(&dir, "dir", "", "The analysis's working directory")
	flag.IntVar(&uid, "uid", -1, "User that downloaded files are given to, so the app can change them; -1 leaves them as written")
	flag.DurationVar(&transferTimeout, "transfer-timeout", 4*time.Hour, "Bound on one file's download or upload")
	flag.BoolVar(&downloadOnStart, "download-on-start", true, "Stage the inputs as soon as the container starts")
	flag.Parse()

	base, err := url.Parse(brokerURL)
	if err != nil || base.Host == "" {
		return fmt.Errorf("--broker-url %q must be an absolute URL", brokerURL)
	}
	if dir == "" {
		return errors.New("--dir is required")
	}
	t := &transfers{
		broker: base,
		dir:    dir,
		uid:    uid,
		client: &http.Client{Timeout: transferTimeout},
		runs:   newRuns(),
	}
	if downloadOnStart {
		t.start(filetransfer.KindDownload)
	}

	srv := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: t.routes(), ReadHeaderTimeout: 30 * time.Second}
	log.Infof("serving file transfers for %s on :%d", dir, port)
	return srv.ListenAndServe()
}
