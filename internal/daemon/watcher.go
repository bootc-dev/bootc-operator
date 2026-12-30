// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/bootc"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const (
	// DefaultPollInterval is the fallback interval for reading host bootc status.
	DefaultPollInterval = 5 * time.Minute

	DefaultOstreePath    = "/proc/1/root/ostree/bootc"
	DefaultComposefsPath = "/proc/1/root/sysroot/state/deploy"
)

type StatusWatcher struct {
	PollInterval  time.Duration
	OstreePath    string
	ComposefsPath string
	Events        chan event.GenericEvent
	NodeName      string
	Executor      bootc.Executor
	Ready         chan struct{}

	// refreshMu serializes refresh() calls, so that a slow read cannot
	// overwrite the result of a newer one.
	refreshMu sync.Mutex

	mu      sync.RWMutex
	cached  *bootc.Status
	started bool

	versionMu   sync.Mutex
	versionDone bool
	version     string
	versionErr  error

	featuresMu   sync.Mutex
	featuresDone bool
	features     bootc.Features
}

// GetFeatures returns the optional bootc features of the host. Like the
// version, the result only changes across a (soft) reboot, so the first
// successful probe is cached. Failures, including unparseable output, are
// not cached and the probe is retried on the next call.
func (w *StatusWatcher) GetFeatures(ctx context.Context) (bootc.Features, error) {
	w.featuresMu.Lock()
	defer w.featuresMu.Unlock()
	if w.featuresDone {
		return w.features, nil
	}
	data, err := w.Executor.SwitchHelp(ctx)
	if err != nil {
		return bootc.Features{}, err
	}
	features, err := bootc.ParseFeatures(data)
	if err != nil {
		return bootc.Features{}, err
	}
	w.features = features
	w.featuresDone = true
	return features, nil
}

// GetVersion returns the host bootc version. The bootc binary lives in
// the read-only host /usr and only changes across a (soft) reboot,
// which also restarts the daemon (barring usroverlay/hotfix), so the
// result of the first successful run, including a parse failure, is
// cached. Failures to run bootc are retried on the next call.
func (w *StatusWatcher) GetVersion(ctx context.Context) (string, error) {
	w.versionMu.Lock()
	defer w.versionMu.Unlock()
	if w.versionDone {
		return w.version, w.versionErr
	}
	data, err := w.Executor.Version(ctx)
	if err != nil {
		return "", err
	}
	w.version, w.versionErr = bootc.ParseVersion(data)
	w.versionDone = true
	return w.version, w.versionErr
}

// GetStatus returns the cached bootc status when the watcher loop is
// running (fsnotify or polling keeps the cache fresh). If the watcher
// has not been started, it always reads fresh from the host.
func (w *StatusWatcher) GetStatus(ctx context.Context) (*bootc.Status, error) {
	w.mu.RLock()
	s := w.cached
	started := w.started
	w.mu.RUnlock()
	if started && s != nil {
		return s, nil
	}
	s, _, err := w.refresh(ctx)
	return s, err
}

// refresh reads bootc status from the host and updates the cache.
// Returns the new status, if the cache has changed or an error.
func (w *StatusWatcher) refresh(ctx context.Context) (*bootc.Status, bool, error) {
	w.refreshMu.Lock()
	defer w.refreshMu.Unlock()

	data, err := w.Executor.Status(ctx)
	if err != nil {
		return nil, false, err
	}
	s, err := bootc.ParseStatus(data)
	if err != nil {
		return nil, false, err
	}
	w.mu.Lock()
	changed := !reflect.DeepEqual(s, w.cached)
	w.cached = s
	w.mu.Unlock()
	return s, changed, nil
}

// Start implements manager.Runnable.
func (w *StatusWatcher) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("status-watcher")

	watchPath := w.resolveWatchPath()

	fsWatcher := w.setupFsnotify(log, watchPath)

	closeFsWatcher := func() {
		if fsWatcher != nil {
			_ = fsWatcher.Close()
			fsWatcher = nil
		}
	}
	defer closeFsWatcher()

	if w.PollInterval <= 0 {
		w.PollInterval = DefaultPollInterval
	}

	// Only start polling once fsnotify is unavailable.
	var ticker *time.Ticker
	var tickerCh <-chan time.Time
	if fsWatcher == nil {
		ticker = time.NewTicker(w.PollInterval)
		tickerCh = ticker.C
	}
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	var evCh <-chan fsnotify.Event
	var errCh <-chan error
	if fsWatcher != nil {
		evCh = fsWatcher.Events
		errCh = fsWatcher.Errors
	}

	w.mu.Lock()
	w.started = true
	w.mu.Unlock()

	if w.Ready != nil {
		close(w.Ready)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-evCh:
			if w.isStatusChange(watchPath, ev) {
				log.V(1).Info("Detected bootc status change via fsnotify")
				w.refreshAndNotify(ctx, log)
			}
		// Tear down fsnotify so the loop continues with polling only.
		// A broken inotify fd never delivers events again, so without this
		// the watcher silently stops reacting to filesystem changes.
		case err := <-errCh:
			log.Error(err, "fsnotify error, degrading to polling only")
			closeFsWatcher()
			evCh = nil
			errCh = nil
			ticker = time.NewTicker(w.PollInterval)
			tickerCh = ticker.C
		case <-tickerCh:
			log.V(1).Info("Polling bootc status")
			w.refreshAndNotify(ctx, log)
		}
	}
}

// refreshAndNotify reads bootc status, updates the cache, and sends
// an event to trigger reconciliation.
func (w *StatusWatcher) refreshAndNotify(ctx context.Context, log logr.Logger) {
	_, changed, err := w.refresh(ctx)
	if err != nil {
		log.Error(err, "Failed to refresh bootc status")
		return
	}
	if !changed {
		return
	}
	w.sendEvent()
}

func (w *StatusWatcher) setupFsnotify(log logr.Logger, watchPath string) *fsnotify.Watcher {
	if watchPath == "" {
		log.Info("No bootc paths to watch found, using polling only")
		return nil
	}

	fsWatcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Error(err, "Failed to create fsnotify watcher, falling back to polling")
		return nil
	}

	if err := fsWatcher.Add(watchPath); err != nil {
		log.Error(err, "Failed to watch path, falling back to polling", "path", watchPath)
		_ = fsWatcher.Close()
		return nil
	}

	log.Info("Watching path for bootc status changes", "path", watchPath)
	return fsWatcher
}

// resolveWatchPath returns the directory to watch for bootc status changes,
// or "" if there is none.
//
// Since bootc 1.17.6, OstreePath might not exist until the first update. In
// that case watch its parent, which reports both its creation and later mtime
// changes.
func (w *StatusWatcher) resolveWatchPath() string {
	for _, path := range []string{w.OstreePath, w.ComposefsPath, filepath.Dir(w.OstreePath)} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// isStatusChange reports whether an event on watchPath can mean that the
// bootc status changed.
func (w *StatusWatcher) isStatusChange(watchPath string, ev fsnotify.Event) bool {
	// The parent of OstreePath also holds the ostree repo and deployments.
	if watchPath == filepath.Dir(w.OstreePath) && ev.Name != w.OstreePath {
		return false
	}
	// ostree backend: mtime change triggers ATTRIB (Chmod).
	// composefs backend: new deploy directory triggers Create.
	return ev.Has(fsnotify.Chmod) || ev.Has(fsnotify.Create)
}

func (w *StatusWatcher) sendEvent() {
	ev := event.GenericEvent{
		Object: &bootcv1alpha1.BootcNode{
			ObjectMeta: metav1.ObjectMeta{Name: w.NodeName},
		},
	}
	select {
	case w.Events <- ev:
	default:
	}
}
