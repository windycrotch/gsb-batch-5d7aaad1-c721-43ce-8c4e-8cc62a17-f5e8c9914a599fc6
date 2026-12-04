package host

import (
	"github.com/bigbadbyte/runbox/internal/brand"
	"os"
	"sync"

	"github.com/bigbadbyte/runbox/internal/runtime"
	"github.com/bigbadbyte/runbox/internal/runtime/docker"
)

func init() {
	runtime.Register(New(dockerEngine(), HostSys{}, &Local{Sys: HostSys{}, Self: selfPath()}))
}

// dockerEngine opens the Docker client on first use (registration needs
// no daemon).
func dockerEngine() func() (Engine, Images, error) {
	var once sync.Once
	var d *docker.Docker
	var err error
	return func() (Engine, Images, error) {
		once.Do(func() { d, err = docker.NewDocker() })
		if err != nil {
			return nil, nil, err
		}
		return d, d, nil
	}
}

// selfPath: this binary, the sandbox helper of every host runner.
func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return "/usr/local/bin/" + brand.Name
	}
	return p
}
