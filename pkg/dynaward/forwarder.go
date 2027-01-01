package dynaward

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

type ForwardConnection struct {
	Conn httpstream.Connection

	StartTime   time.Time
	lastUsedAt  atomic.Int64 // unix nanos
	Namespace   string
	ServiceName string
	ServicePort string
	PodUID      string
	PodName     string
	PodPort     int
}

// Touch updates the last-used timestamp on this connection.
func (fc *ForwardConnection) Touch() {
	fc.lastUsedAt.Store(time.Now().UnixNano())
}

// LastUsedAt returns the time this connection was last used.
func (fc *ForwardConnection) LastUsedAt() time.Time {
	n := fc.lastUsedAt.Load()
	if n == 0 {
		return fc.StartTime
	}
	return time.Unix(0, n)
}

// IsHealthy returns true if the underlying SPDY connection is still open.
func (fc *ForwardConnection) IsHealthy() bool {
	select {
	case <-fc.Conn.CloseChan():
		return false
	default:
		return true
	}
}

// inflightEntry tracks an in-progress connection creation for a single hostport.
type inflightEntry struct {
	done chan struct{}
	err  error // non-nil only for non-retryable errors; set before done is closed
}

type ForwardPool struct {
	Client *kubernetes.Clientset
	Config *rest.Config
	Logger *slog.Logger

	ConnectTimeout    time.Duration
	IdleTimeout       time.Duration
	ConnectionTTL     time.Duration
	MaxConnsPerService int
	AllowedNamespaces []string

	startTime  time.Time
	listenAddr string
	cache      map[string]*connectionSet
	inflight   map[string]*inflightEntry
	mut        sync.RWMutex
	ctx        context.Context
	dialFunc   func(ctx context.Context, hostport string, exclude []string) (*ForwardConnection, error)
}

type forwardPoolContextKey struct{}

func InjectForwardPool(r *http.Request, fwd *ForwardPool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), forwardPoolContextKey{}, fwd))
}

func ExtractForwardPool(r *http.Request) *ForwardPool {
	return r.Context().Value(forwardPoolContextKey{}).(*ForwardPool)
}

func (fwd *ForwardPool) Close() {
	fwd.mut.Lock()
	defer fwd.mut.Unlock()

	for hostport, cs := range fwd.cache {
		cs.closeAll()
		delete(fwd.cache, hostport)
	}
}

// StartReaper launches a background goroutine that evicts idle and expired
// connections. It stops when the pool's context is cancelled.
func (fwd *ForwardPool) StartReaper() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			fwd.reapConnections()
		case <-fwd.ctx.Done():
			return
		}
	}
}

func (fwd *ForwardPool) reapConnections() {
	now := time.Now()
	fwd.mut.Lock()
	defer fwd.mut.Unlock()

	for hostport, cs := range fwd.cache {
		// Iterate backwards so removal by index is safe.
		for i := len(cs.conns) - 1; i >= 0; i-- {
			fc := cs.conns[i]
			idle := now.Sub(fc.LastUsedAt())
			age := now.Sub(fc.StartTime)

			reap := false
			if fwd.IdleTimeout > 0 && idle > fwd.IdleTimeout {
				fwd.Logger.Info("Reaping idle connection", "host:port", hostport, "pod", fc.PodName, "idle", idle.Round(time.Second))
				reap = true
			} else if fwd.ConnectionTTL > 0 && age > fwd.ConnectionTTL {
				fwd.Logger.Info("Reaping expired connection", "host:port", hostport, "pod", fc.PodName, "age", age.Round(time.Second))
				reap = true
			}

			if reap {
				fc.Conn.Close()
				cs.conns = append(cs.conns[:i], cs.conns[i+1:]...)
				connectionsReapedTotal.Inc()
			}
		}
		if cs.len() == 0 {
			delete(fwd.cache, hostport)
		}
	}
}

// retryBackoffs defines the delays between retry attempts when creating a new
// connection. The first attempt runs immediately; subsequent attempts wait for
// the corresponding duration before retrying.
var retryBackoffs = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

// ConnectionFor finds an existing healthy connection to a pod, or creates one
// if none exists or no healthy connections are available. Concurrent callers for
// the same hostport coalesce into a single creation attempt; callers for
// different hostports proceed in parallel without blocking each other.
//
// After returning the first connection, a background goroutine fills the
// connection set to MaxConnsPerService if more pods are available.
func (fwd *ForwardPool) ConnectionFor(ctx context.Context, hostport string) (*ForwardConnection, error) {
	for {
		// Fast path — read lock
		fwd.mut.RLock()
		if cs, ok := fwd.cache[hostport]; ok {
			if fc := cs.pick(); fc != nil {
				fwd.mut.RUnlock()
				fwd.Logger.Debug("Reusing connection", "host:port", hostport)
				fc.Touch()
				return fc, nil
			}
		}
		fwd.mut.RUnlock()

		// Slow path — write lock for brief map operations only
		fwd.mut.Lock()

		// Recheck cache under write lock
		if cs, ok := fwd.cache[hostport]; ok {
			if fc := cs.pick(); fc != nil {
				fwd.mut.Unlock()
				fwd.Logger.Debug("Reusing connection", "host:port", hostport)
				fc.Touch()
				return fc, nil
			}
			// All connections unhealthy — remove the set
			cs.closeAll()
			delete(fwd.cache, hostport)
		}

		// Check if another goroutine is already creating this connection
		if entry, ok := fwd.inflight[hostport]; ok {
			fwd.mut.Unlock()
			// Wait for the in-progress creation to finish or context cancellation
			select {
			case <-entry.done:
				if entry.err != nil {
					return nil, entry.err
				}
				// Creator succeeded or had a retryable failure; loop back to
				// pick up the cached connection or become the new creator.
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		// We are the creator — register inflight entry and release the lock
		entry := &inflightEntry{done: make(chan struct{})}
		fwd.inflight[hostport] = entry
		fwd.mut.Unlock()

		fwd.Logger.Debug("Creating new connection", "host:port", hostport)
		newConn, err := fwd.createWithRetries(ctx, hostport, nil)

		// Re-acquire lock for brief map updates
		fwd.mut.Lock()
		delete(fwd.inflight, hostport)
		if err == nil {
			cs := fwd.cache[hostport]
			if cs == nil {
				cs = &connectionSet{}
				fwd.cache[hostport] = cs
			}
			cs.add(newConn)
			go fwd.monitorConnection(hostport, newConn)

			// Kick off background expansion if we have room for more connections
			if fwd.MaxConnsPerService > 1 && cs.len() < fwd.MaxConnsPerService {
				go fwd.expandConnectionSet(hostport, fwd.MaxConnsPerService)
			}
		} else if !isRetryableError(err) {
			entry.err = err
		}
		fwd.mut.Unlock()

		close(entry.done) // wake all waiters
		return newConn, err
	}
}

// errPodsExhausted reports that every eligible pod was excluded. A service with
// fewer pods than the connection limit hits this in normal use, so it does not
// count as a failed connection.
var errPodsExhausted = errors.New("no eligible pods left outside the connection set")

// createWithRetries attempts to create a new connection for the given hostport,
// retrying transient (5xx) failures with exponential backoff. Pods with UIDs in
// exclude are never chosen.
func (fwd *ForwardPool) createWithRetries(ctx context.Context, hostport string, exclude []string) (*ForwardConnection, error) {
	dialCtx := ctx
	if fwd.ConnectTimeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, fwd.ConnectTimeout)
		defer cancel()
	}

	dial := fwd.newConnectionFor
	if fwd.dialFunc != nil {
		dial = fwd.dialFunc
	}

	maxAttempts := len(retryBackoffs) + 1
	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			fwd.Logger.Debug("Retrying connection", "host:port", hostport, "attempt", attempt+1, "error", lastErr)
			select {
			case <-time.After(retryBackoffs[attempt-1]):
			case <-dialCtx.Done():
				connectionsFailedTotal.Inc()
				return nil, lastErr
			}
		}

		conn, err := dial(dialCtx, hostport, exclude)
		if err == nil {
			connectionsCreatedTotal.Inc()
			return conn, nil
		}
		if errors.Is(err, errPodsExhausted) {
			return nil, err
		}

		lastErr = err
		if !isRetryableError(err) {
			connectionsFailedTotal.Inc()
			return nil, err
		}
	}

	connectionsFailedTotal.Inc()
	return nil, lastErr
}

func (fwd *ForwardPool) monitorConnection(hostport string, conn *ForwardConnection) {
	select {
	case <-conn.Conn.CloseChan():
		fwd.mut.Lock()
		cs, ok := fwd.cache[hostport]
		if ok {
			cs.remove(conn)
			if cs.len() == 0 {
				delete(fwd.cache, hostport)
			}
		}
		needExpand := ok && cs.len() > 0 && fwd.MaxConnsPerService > 1 && cs.len() < fwd.MaxConnsPerService
		fwd.mut.Unlock()
		fwd.Logger.Debug("Connection closed", "host:port", hostport, "pod", conn.PodName)
		if needExpand {
			go fwd.expandConnectionSet(hostport, fwd.MaxConnsPerService)
		}
	case <-fwd.ctx.Done():
	}
}

// expandConnectionSet fills the connection set for hostport up to maxConns in
// the background. It re-lists pods and excludes pods already in the set.
func (fwd *ForwardPool) expandConnectionSet(hostport string, maxConns int) {
	for {
		// Check how many we need under read lock.
		fwd.mut.RLock()
		cs, ok := fwd.cache[hostport]
		if !ok || cs.len() >= maxConns {
			fwd.mut.RUnlock()
			return
		}
		held := cs.podUIDs()
		fwd.mut.RUnlock()

		// Check context before creating.
		select {
		case <-fwd.ctx.Done():
			return
		default:
		}

		newConn, err := fwd.createWithRetries(fwd.ctx, hostport, held)
		if errors.Is(err, errPodsExhausted) {
			fwd.Logger.Debug("No more pods to expand to", "host:port", hostport, "set_size", len(held))
			return
		}
		if err != nil {
			fwd.Logger.Debug("Background expansion failed", "host:port", hostport, "error", err)
			return
		}

		// Check for duplicates and add under write lock.
		fwd.mut.Lock()
		cs, ok = fwd.cache[hostport]
		if !ok || cs.len() >= maxConns {
			// Set was removed or filled by another goroutine.
			fwd.mut.Unlock()
			newConn.Conn.Close()
			return
		}

		// Check if this pod UID is already in the set (race with another expander).
		if slices.Contains(cs.podUIDs(), newConn.PodUID) {
			fwd.mut.Unlock()
			newConn.Conn.Close()
			fwd.Logger.Debug("Duplicate pod in expansion, skipping", "host:port", hostport, "pod", newConn.PodName)
			return
		}

		cs.add(newConn)
		size := cs.len()
		go fwd.monitorConnection(hostport, newConn)
		fwd.mut.Unlock()

		fwd.Logger.Debug("Expanded connection set", "host:port", hostport, "pod", newConn.PodName, "set_size", size)
	}
}

// isNamespaceAllowed returns true if the given namespace is permitted by the
// pool's AllowedNamespaces list. An empty list allows all namespaces.
func (fwd *ForwardPool) isNamespaceAllowed(ns string) bool {
	if len(fwd.AllowedNamespaces) == 0 {
		return true
	}
	return slices.Contains(fwd.AllowedNamespaces, ns)
}

// newConnectionFor creates a new forwarding connection for a specific hostport,
// to a pod whose UID is not in exclude.
func (fwd *ForwardPool) newConnectionFor(ctx context.Context, hostport string, exclude []string) (*ForwardConnection, error) {
	svcName, nsName, portStr, err := parseHost(hostport)
	if err != nil {
		return nil, NewForwardError(http.StatusBadRequest, "malformed host", err)
	}

	if !fwd.isNamespaceAllowed(nsName) {
		return nil, NewForwardError(http.StatusForbidden,
			fmt.Sprintf("namespace %q is not in the allowed list", nsName), nil)
	}

	fc := &ForwardConnection{
		StartTime:   time.Now(),
		Namespace:   nsName,
		ServiceName: svcName,
		ServicePort: portStr,
	}
	fc.Touch()

	fwd.Logger.Debug("Find service", "service_name", svcName, "namespace", nsName, "port", portStr)
	svc, err := fwd.Client.CoreV1().Services(nsName).Get(ctx, svcName, metav1.GetOptions{})
	if err != nil {
		return nil, NewForwardError(http.StatusNotFound, fmt.Sprintf("cannot find service %s/%s", nsName, svcName), err)
	}

	podPort := ""
	portNum, _ := strconv.Atoi(portStr)
	for _, svcPort := range svc.Spec.Ports {
		if svcPort.Name == portStr || int(svcPort.Port) == portNum {
			podPort = svcPort.TargetPort.String()
			break
		}
	}

	if podPort == "" || podPort == "<nil>" {
		return nil, NewForwardError(http.StatusNotFound,
			fmt.Sprintf("service %s in namespace %s does not have port %s defined", svcName, nsName, portStr), nil)
	}

	listOpts := metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String(),
	}
	pl, err := fwd.Client.CoreV1().Pods(nsName).List(ctx, listOpts)
	if err != nil {
		return nil, NewForwardError(http.StatusBadGateway, "cannot list pods", err)
	}

	targetPods := selectPods(pl.Items, 1, exclude, fwd.Logger)
	if len(targetPods) == 0 {
		if len(exclude) > 0 {
			return nil, errPodsExhausted
		}
		return nil, NewForwardError(http.StatusServiceUnavailable,
			fmt.Sprintf("no healthy pod matching selector %q", listOpts.LabelSelector), nil)
	}
	targetPod := targetPods[0]
	fc.PodUID = string(targetPod.UID)
	fc.PodName = targetPod.Name

	for _, container := range targetPod.Spec.Containers {
		for _, port := range container.Ports {
			if port.Name == podPort || strconv.Itoa(int(port.ContainerPort)) == podPort {
				fc.PodPort = int(port.ContainerPort)
			}
		}
	}

	if fc.PodPort == 0 {
		return nil, NewForwardError(http.StatusBadGateway,
			fmt.Sprintf("service %s in namespace %s has port %s defined, but does not map to a valid port on any pod matching the service's selectors", svcName, nsName, portStr), nil)
	}

	pfr := fwd.Client.RESTClient().Post().Prefix("api/v1").Namespace(targetPod.Namespace).Resource("pods").Name(targetPod.Name).SubResource("portforward")
	rt, up, err := spdy.RoundTripperFor(fwd.Config)
	if err != nil {
		return nil, NewForwardError(http.StatusBadGateway, "cannot create roundtripper", err)
	}

	hc := &http.Client{
		Transport: rt,
	}
	if fwd.ConnectTimeout > 0 {
		hc.Timeout = fwd.ConnectTimeout
	}
	sd := spdy.NewDialer(up, hc, "POST", pfr.URL())
	conn, _, err := sd.Dial(portforward.PortForwardProtocolV1Name)
	if err != nil {
		return nil, NewForwardError(http.StatusBadGateway, fmt.Sprintf("cannot dial %s", pfr.URL().String()), err)
	}

	fc.Conn = conn
	return fc, nil
}

// selectPods picks up to count pods from the list, preferring Running+Ready
// pods. It falls back to unready pods only when no pod is ready, and an excluded
// ready pod still counts as ready. Pods with UIDs in exclude are skipped.
// Candidates are shuffled for cross-proxy diversity. Returns nil if no eligible
// pods remain.
func selectPods(pods []corev1.Pod, count int, exclude []string, logger *slog.Logger) []*corev1.Pod {
	excludeSet := make(map[string]struct{}, len(exclude))
	for _, uid := range exclude {
		excludeSet[uid] = struct{}{}
	}

	anyReady := false
	var ready, running []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		podReady := isPodReady(p)
		anyReady = anyReady || podReady

		if _, excluded := excludeSet[string(p.UID)]; excluded {
			continue
		}
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		if podReady {
			ready = append(ready, p)
		} else {
			running = append(running, p)
		}
	}

	candidates := ready
	if !anyReady {
		candidates = running
		if len(candidates) > 0 {
			logger.Warn("No ready pods found, falling back to running pods")
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	rand.Shuffle(len(candidates), func(i, j int) {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	})

	if count > len(candidates) {
		count = len(candidates)
	}
	return candidates[:count]
}

// isPodReady returns true if the pod is Running and has the PodReady condition
// set to True.
func isPodReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func parseHost(hostport string) (string, string, string, error) {
	host := hostport
	port := "80"
	if strings.Contains(host, ":") {
		h, p, err := net.SplitHostPort(hostport)
		if err != nil {
			return "", "", port, err
		}

		host = h
		port = p
	}

	if !strings.HasSuffix(host, ".cluster.local") {
		return "", "", port, fmt.Errorf("expected host %s to end in .cluster.local", host)
	}

	segs := strings.Split(host, ".")
	if len(segs) < 5 {
		return "", "", port, fmt.Errorf("expected at least 5 dot-separated segments, but found %d", len(segs))
	}

	return segs[0], segs[1], port, nil
}
