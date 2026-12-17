package modgearman

import (
	"bufio"
	"bytes"
	"fmt"
	"math"
	"net"
	"net/http"
	hpprof "net/http/pprof"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	time "time"
)

const (
	// DefaultConnectionTimeout sets the default connection timeout for tcp connections
	DefaultConnectionTimeout = 30

	// UtilizationWatermarkLow sets the lower mark when deciding if worker should be reduced
	UtilizationWatermarkLow = 90
)

/*
* starts the min workers
* manages the worker list
* spawns new workers if needed
* kills worker being to old
 */

type mainWorker struct {
	activeWorkers       int
	workerUtilization   int
	workerMap           map[string]*worker
	workerMapLock       *sync.RWMutex
	statusWorker        *worker
	min1                float64
	min5                float64
	min15               float64
	memTotal            uint64
	memFree             uint64
	resourceLimited     atomic.Bool
	stoppingAll         atomic.Bool // set while StopAllWorker runs, no new workers may be started
	maxOpenFiles        uint64
	maxPossibleWorker   int
	curBallooningWorker int
	cfg                 *config
	key                 []byte
	tasks               int
	idleSince           time.Time
	sinkTicks           uint64
	spawnTicks          uint64
	serverStatus        map[string]string
	running             bool
	cpuProfileHandler   *os.File
}

func newMainWorker(configuration *config, key []byte, workerMap map[string]*worker) *mainWorker {
	wrk := &mainWorker{
		activeWorkers: 0,
		key:           key,
		cfg:           configuration,
		workerMap:     workerMap,
		workerMapLock: new(sync.RWMutex),
		idleSince:     time.Now(),
		serverStatus:  make(map[string]string),
	}
	atomic.StoreInt64(&aIsRunning, 1)
	wrk.InitDebugOptions()
	wrk.RetryFailedConnections()
	initializeResultServerConsumers(wrk.cfg)
	initializeDupServerConsumers(wrk.cfg)

	return wrk
}

func (w *mainWorker) InitDebugOptions() {
	if w.cfg.flagProfile != "" {
		if w.cfg.flagCPUProfile != "" || w.cfg.flagMemProfile != "" {
			log.Errorf("ERROR: either use --debug-profile or --cpu/memprofile, not both")
			cleanExit(ExitCodeError)
		}
		runtime.SetBlockProfileRate(BlockProfileRateInterval)
		runtime.SetMutexProfileFraction(BlockProfileRateInterval)
		go func() {
			defer logPanicExit()
			_ = hpprof.Handler("/debug/pprof/")
			err := http.ListenAndServe(w.cfg.flagProfile, http.DefaultServeMux)
			if err != nil {
				log.Warnf("http.ListenAndServe finished with: %e", err)
			}
		}()

		log.Warnf("pprof profiler listening at http://%s/debug/pprof/", w.cfg.flagProfile)
	}

	if w.cfg.flagCPUProfile != "" {
		runtime.SetBlockProfileRate(BlockProfileRateInterval)
		cpuProfileHandler, err := os.Create(w.cfg.flagCPUProfile)
		if err != nil {
			log.Errorf("ERROR: could not create CPU profile: %s", err.Error())
			cleanExit(ExitCodeError)
		}
		if err := pprof.StartCPUProfile(cpuProfileHandler); err != nil {
			log.Errorf("ERROR: could not start CPU profile: %s", err.Error())
			cleanExit(ExitCodeError)
		}
		w.cpuProfileHandler = cpuProfileHandler
	}
}

// manageWorkers starts the min workers, manages the worker list, spawns new
// workers if needed and retires workers that are no longer needed.
// While StopAllWorker is in flight it must not start new workers or accept new
// jobs, otherwise fresh workers grab requeued jobs and their results get canceled.
func (w *mainWorker) manageWorkers(initialStart int) (reason string) {
	if w.stoppingAll.Load() {
		log.Tracef("manageWorkers: skipped, worker stop in progress")

		return ""
	}
	// if there are no servers, we cannot do anything
	if len(w.ActiveServerList()) == 0 {
		w.sinkTicks = 0
		w.spawnTicks = 0
		log.Debug("manageWorkers: no active gearmand servers available, skipping worker management")

		return ""
	}

	// start status worker
	if w.statusWorker == nil {
		w.statusWorker = newStatusWorker(w.cfg, w)
	}

	activeWorkers := 0
	w.workerMapLock.RLock()
	totalWorker := len(w.workerMap)
	for _, w := range w.workerMap {
		if w.activeJobs.Load() > 0 {
			activeWorkers++
		}
	}
	w.workerMapLock.RUnlock()
	w.activeWorkers = activeWorkers
	log.Tracef("manageWorkers: total: %d, active: %d (min: %d, max: %d)",
		totalWorker, activeWorkers, w.cfg.minWorker, w.cfg.maxWorker)
	workerCount.Set(float64(totalWorker))
	workingWorkerCount.Set(float64(activeWorkers))
	idleWorkerCount.Set(float64(totalWorker - activeWorkers))

	// as long as there are to few workers start them without a limit
	minWorker := w.cfg.minWorker
	if initialStart > 0 {
		minWorker = initialStart
	}
	log.Tracef("manageWorkers: total: %d, active: %d, minWorker: %d", totalWorker, activeWorkers, minWorker)
	for i := minWorker - totalWorker; i > 0; i-- {
		log.Tracef("manageWorkers: starting minworker: %d, %d", minWorker-totalWorker, i)
		worker := newWorker("check", w.cfg, w)
		w.registerWorker(worker)
		w.idleSince = time.Now()
	}

	if totalWorker > 0 {
		w.workerUtilization = (activeWorkers * 100) / totalWorker
	} else {
		w.workerUtilization = 0
	}

	w.updateLoadAvg()
	w.updateMemInfo()
	reason = w.adjustWorkers()

	newTotalWorker := w.workerCount()
	if newTotalWorker != totalWorker {
		log.Debugf("adjusted workers: %d (utilization: %d%%)", newTotalWorker, w.workerUtilization)
	}

	return reason
}

func (w *mainWorker) adjustWorkers() string {
	ok, reason := w.checkLoads()
	if ok {
		ok, reason = w.checkMemory()
	}
	w.resourceLimited.Store(!ok)
	if !ok {
		// only report the limit if a spawn would have happened at all
		canSpawn := w.cfg.spawnRate != 0 && w.workerCount() < w.cfg.maxWorker
		w.spawnTicks = 0
		w.idleSince = time.Time{}
		w.reduceWorkers(true)

		if !canSpawn {
			return ""
		}

		return reason
	}

	total := w.workerCount()
	if w.activeWorkers < total {
		w.spawnTicks = 0
		if w.idleLongEnough(total) {
			w.reduceWorkers(false)
		} else {
			w.sinkTicks = 0
		}

		return ""
	}
	w.idleSince = time.Time{}
	w.sinkTicks = 0
	// start new workers at spawn speed
	for range workerBudget(w.cfg.spawnRate, &w.spawnTicks, w.cfg.maxWorker-total) {
		log.Tracef("manageWorkers: starting one...")
		worker := newWorker("check", w.cfg, w)
		w.registerWorker(worker)
		w.idleSince = time.Now()
	}

	return ""
}

// check if we have too many workers (less than 90% UtilizationWatermarkLow) active and above minWorker)
func (w *mainWorker) idleLongEnough(total int) bool {
	// below minimum level
	if total <= w.cfg.minWorker {
		w.idleSince = time.Time{}

		return false
	}
	// above 90% (UtilizationWatermarkLow) utilization
	if (w.activeWorkers*100)/total >= UtilizationWatermarkLow {
		w.idleSince = time.Time{}

		return false
	}
	// start the idle timeout when utilization first drops below the watermark
	if w.idleSince.IsZero() {
		w.idleSince = time.Now()

		return false
	}

	return time.Since(w.idleSince) > time.Duration(w.cfg.idleTimeout)*time.Second
}

func workerBudget(rate float64, ticks *uint64, limit int) int {
	if rate == 0 || limit <= 0 {
		*ticks = 0

		return 0
	}
	*ticks++
	if rate >= float64(limit) {
		return limit
	}
	// Compute cumulative quotas so repeated additions of 0.1 don't delay the tenth tick.
	previous := math.Floor(float64(*ticks-1) * rate)

	return int(math.Floor(float64(*ticks)*rate) - previous)
}

func (w *mainWorker) reduceWorkers(includeBusy bool) {
	if w.cfg.sinkRate == 0 {
		return
	}
	w.workerMapLock.RLock()
	defer w.workerMapLock.RUnlock()
	remaining := len(w.workerMap)
	eligible := false
	for _, worker := range w.workerMap {
		if worker.stopping.Load() {
			remaining--
		} else if includeBusy || worker.activeJobs.Load() == 0 {
			eligible = true
		}
	}
	if remaining <= w.cfg.minWorker || !eligible {
		w.sinkTicks = 0

		return
	}
	budget := workerBudget(w.cfg.sinkRate, &w.sinkTicks, remaining-w.cfg.minWorker)
	for _, busy := range []bool{false, true} {
		if busy && !includeBusy {
			return
		}
		for _, worker := range w.workerMap {
			if remaining <= w.cfg.minWorker || budget <= 0 {
				return
			}
			if (worker.activeJobs.Load() > 0) == busy && worker.stopping.CompareAndSwap(false, true) {
				remaining--
				budget--
				log.Debugf("manageWorkers: retiring worker %s (busy: %t)", worker.id, busy)
				go worker.Shutdown()
			}
		}
	}
}

func (w *mainWorker) workerCount() int {
	w.workerMapLock.RLock()
	defer w.workerMapLock.RUnlock()

	return len(w.workerMap)
}

// applyConfigChanges reloads configuration and returns true if config has been reloaded and no restart is required
// returns false if mainloop needs to be restarted
func (w *mainWorker) applyConfigChanges() (restartRequired bool, cfg *config) {
	cfg, err := initConfiguration("mod_gearman_worker", w.cfg.build, printUsage, checkForReasonableConfig)
	if err != nil {
		restartRequired = false
		log.Errorf("cannot reload configuration: %s", err.Error())

		return restartRequired, cfg
	}

	// restart prometheus if necessary
	if cfg.prometheusServer != w.cfg.prometheusServer {
		stopPrometheus(prometheusListener)
		prometheusListener = startPrometheus(cfg)
	}

	// restart epn worker if necessary
	switch {
	case cfg.enableEmbeddedPerl != w.cfg.enableEmbeddedPerl,
		cfg.usePerlCache != w.cfg.usePerlCache,
		cfg.debug != w.cfg.debug:
		if ePNServer != nil {
			ePNServer.Stop(ePNGraceDelay)
			ePNServer = nil
		}
		log.Debugf("restarting epn worker")
		startEmbeddedPerl(cfg)
	}

	// do we have to restart our worker routines?
	switch {
	case strings.Join(cfg.server, "\n") != strings.Join(w.cfg.server, "\n"):
		restartRequired = true
	case strings.Join(cfg.dupserver, "\n") != strings.Join(w.cfg.dupserver, "\n"):
		restartRequired = true
	case cfg.dupServerBacklogQueueSize != w.cfg.dupServerBacklogQueueSize:
		restartRequired = true
	case cfg.host != w.cfg.host:
		restartRequired = true
	case cfg.service != w.cfg.service:
		restartRequired = true
	case strings.Join(cfg.hostgroups, "\n") != strings.Join(w.cfg.hostgroups, "\n"):
		restartRequired = true
	case strings.Join(cfg.servicegroups, "\n") != strings.Join(w.cfg.servicegroups, "\n"):
		restartRequired = true
	case cfg.eventhandler != w.cfg.eventhandler:
		restartRequired = true
	case cfg.notifications != w.cfg.notifications:
		restartRequired = true
	}

	// reopen logfile
	createLogger(cfg)

	if restartRequired {
		log.Debugf("reloading configuration finished, worker need to be restarted")
	} else {
		// recreate cipher
		key := getKey(cfg)
		myCipher = createCipher(key, cfg.encryption)
		if w.cfg.sinkRate != cfg.sinkRate {
			w.sinkTicks = 0
		}
		if w.cfg.spawnRate != cfg.spawnRate {
			w.spawnTicks = 0
		}
		w.cfg = cfg
		log.Debugf("reloading configuration finished, no worker restart necessary")
	}

	return restartRequired, cfg
}

// reads the avg loads from /procs/loadavg
func (w *mainWorker) updateLoadAvg() {
	if w.cfg.loadLimit1 <= 0 && w.cfg.loadLimit5 <= 0 && w.cfg.loadLimit15 <= 0 {
		return
	}
	file, err := os.Open("/proc/loadavg")
	if err != nil {
		return
	}
	scanner := bufio.NewScanner(file)
	// read first line:
	scanner.Scan()
	firstline := scanner.Text()
	values := strings.Fields(firstline)

	if len(values) >= 3 {
		w.min1 = getFloat(values[0])
		w.min5 = getFloat(values[1])
		w.min15 = getFloat(values[2])
	}
	file.Close()
}

// checks all the load limits, if values are set
func (w *mainWorker) checkLoads() (ok bool, reason string) {
	if w.cfg.loadLimit1 <= 0 && w.cfg.loadLimit5 <= 0 && w.cfg.loadLimit15 <= 0 {
		return true, ""
	}

	if w.cfg.loadLimit1 > 0 && w.min1 > 0 && w.cfg.loadLimit1 < w.min1 {
		reason = fmt.Sprintf("cannot start any more worker, load1 is too high: %f > %f", w.min1, w.cfg.loadLimit1)
		log.Debug(reason)

		return false, reason
	}

	if w.cfg.loadLimit5 > 0 && w.min5 > 0 && w.cfg.loadLimit5 < w.min5 {
		reason = fmt.Sprintf("cannot start any more worker, load5 is too high: %f > %f", w.min5, w.cfg.loadLimit5)
		log.Debug(reason)

		return false, reason
	}

	if w.cfg.loadLimit15 > 0 && w.min15 > 0 && w.cfg.loadLimit15 < w.min15 {
		reason = fmt.Sprintf("cannot start any more worker, load15 is too high: %f > %f", w.min15, w.cfg.loadLimit15)
		log.Debug(reason)

		return false, reason
	}

	return true, ""
}

// reads the total/free memory by parsing /proc/meminfo
func (w *mainWorker) updateMemInfo() {
	if w.cfg.memLimit <= 0 {
		return
	}
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return
	}
	scanner := bufio.NewScanner(file)
	numLines := 3 // number of lines we are interested in
	w.memFree = 0
	w.memTotal = 0
	for scanner.Scan() && numLines > 0 {
		switch {
		// use MemFree as fallback, MemAvailable is the value we want to use
		case bytes.HasPrefix(scanner.Bytes(), []byte(`MemFree:`)):
			values := strings.Fields(scanner.Text())
			if len(values) >= 1 && w.memFree == 0 {
				w.memFree = uint64(getFloat(values[1]))
			}
		case bytes.HasPrefix(scanner.Bytes(), []byte(`MemAvailable:`)):
			values := strings.Fields(scanner.Text())
			if len(values) >= 1 {
				w.memFree = uint64(getFloat(values[1]))
			}
		case bytes.HasPrefix(scanner.Bytes(), []byte(`MemTotal:`)):
			values := strings.Fields(scanner.Text())
			if len(values) >= 1 {
				w.memTotal = uint64(getFloat(values[1]))
			}
		default:
			continue
		}
		numLines--
	}
	file.Close()
}

// checks the memory threshold in percent
func (w *mainWorker) checkMemory() (ok bool, reason string) {
	if w.cfg.memLimit <= 0 {
		return true, ""
	}

	if w.memTotal <= 0 {
		return true, ""
	}

	usedPercent := 100 - (w.memFree*100)/w.memTotal
	if w.cfg.memLimit > 0 && usedPercent >= w.cfg.memLimit {
		reason := fmt.Sprintf(
			"cannot start any more worker, memory usage is too high: %d%% > %d%% (free: %s)",
			usedPercent,
			w.cfg.memLimit,
			bytes2Human(w.memFree*1024),
		)
		log.Debug(reason)

		return false, reason
	}

	return true, ""
}

func (w *mainWorker) unregisterWorker(worker *worker) {
	switch worker.what {
	case "check":
		w.workerMapLock.Lock()
		delete(w.workerMap, worker.id)
		w.workerMapLock.Unlock()
	case "status":
		w.statusWorker = nil
	}
}

func (w *mainWorker) registerWorker(worker *worker) {
	if worker == nil {
		return
	}
	switch worker.what {
	case "check":
		w.workerMapLock.Lock()
		if !worker.stopping.Load() {
			w.workerMap[worker.id] = worker
		}
		w.workerMapLock.Unlock()
	case "status":
		if w.statusWorker != nil {
			log.Errorf("duplicate status worker started")
		}
		w.statusWorker = worker
	}
}

// RetryFailedConnections updates status of failed servers
// returns true if server list has changed
func (w *mainWorker) RetryFailedConnections() bool {
	changed := false
	for _, address := range w.cfg.server {
		w.workerMapLock.RLock()
		status, statusKnown := w.serverStatus[address]
		w.workerMapLock.RUnlock()
		wasReachable := statusKnown && status == ""
		con, err := net.DialTimeout("tcp", address, DefaultConnectionTimeout*time.Second)
		w.workerMapLock.Lock()
		if err != nil {
			w.serverStatus[address] = err.Error()
			if wasReachable {
				changed = true
			}
		} else {
			con.Close()
			w.serverStatus[address] = ""
			if !wasReachable {
				changed = true
			}
		}
		w.workerMapLock.Unlock()
		if wasReachable && err != nil {
			log.Warnf("gearmand %s: reachable -> unreachable (TCP probe failed: %v)", address, err)
		} else if statusKnown && !wasReachable && err == nil {
			log.Warnf("gearmand %s: unreachable -> reachable (TCP probe succeeded; previous error: %s)", address, status)
		}
	}

	return changed
}

// ActiveServerList returns list of active servers
func (w *mainWorker) ActiveServerList() (servers []string) {
	w.workerMapLock.RLock()
	defer w.workerMapLock.RUnlock()

	servers = make([]string, 0)
	for _, address := range w.cfg.server {
		if w.serverStatus[address] == "" {
			servers = append(servers, address)
		}
	}

	return
}

// GetServerStatus returns server status for given address
func (w *mainWorker) GetServerStatus(addr string) (err string) {
	w.workerMapLock.RLock()
	defer w.workerMapLock.RUnlock()

	err = w.serverStatus[addr]

	return err
}

// SetServerStatus sets server status for given address
func (w *mainWorker) SetServerStatus(addr, err string) {
	w.workerMapLock.Lock()
	defer w.workerMapLock.Unlock()
	w.serverStatus[addr] = err
}

// Shutdown stop main worker
func (w *mainWorker) Shutdown(exitState MainStateType) {
	w.running = false
	w.StopAllWorker(exitState)

	// wait 5 seconds for result queue to empty
	for range 5 {
		if len(resultServerQueue) == 0 {
			break
		}
		time.Sleep(1 * time.Second)
	}

	if w.cpuProfileHandler != nil {
		pprof.StopCPUProfile()
		w.cpuProfileHandler.Close()
		log.Warnf("cpu profile written to: %s", w.cfg.flagCPUProfile)
	}
	terminateDupServerConsumers()
	terminateResultServerConsumers()
}

// StopAllWorker stops all check worker and the status worker
func (w *mainWorker) StopAllWorker(state MainStateType) {
	w.stoppingAll.Store(true)
	defer w.stoppingAll.Store(false)
	w.workerMapLock.RLock()
	workerNum := len(w.workerMap)
	w.workerMapLock.RUnlock()
	log.Infof("stopping all workers: %d registered check workers", workerNum)
	w.workerMapLock.RLock()
	if workerNum == 0 {
		w.workerMapLock.RUnlock()
		w.StopStatusWorker()

		return
	}

	exited := make(chan int, workerNum)
	for _, wrk := range w.workerMap {
		log.Tracef("worker removed...")
		go func(wo *worker, ch chan int) {
			defer logPanicExit()
			// this might take a while, because it waits for the current job to complete
			wo.Shutdown()
			ch <- 1
		}(wrk, exited)
	}
	w.workerMapLock.RUnlock()

	// do not wait on shutdown via sigint
	wait := 5 * time.Second
	if state == Shutdown {
		wait = 1 * time.Second
	}

	// wait to end all worker
	timeout := time.NewTimer(wait)
	alreadyExited := 0
	for alreadyExited < workerNum {
		select {
		case <-timeout.C:
			log.Infof("%s timeout hit while waiting for all workers to stop, remaining: %d", wait, workerNum-alreadyExited)
			w.StopStatusWorker()
			// cancel remaining worker
			w.workerMapLock.RLock()
			for _, wo := range w.workerMap {
				wo.Cancel()
			}
			w.workerMapLock.RUnlock()

			return
		case <-exited:
			alreadyExited++
			log.Tracef("worker %d/%d exited", alreadyExited, workerNum)
			if alreadyExited >= workerNum {
				timeout.Stop()
				w.StopStatusWorker()

				return
			}
		}
	}
}

// StopStatusWorker stops all check worker and the status worker
func (w *mainWorker) StopStatusWorker() {
	if w.statusWorker == nil {
		return
	}
	log.Debugf("statusworker removed...")
	w.statusWorker.Shutdown()
	w.statusWorker = nil
}

// convert bytes into a human readable string
func bytes2Human(num uint64) string {
	const unit = 1024
	if num < unit {
		return fmt.Sprintf("%d B", num)
	}
	div, exp := unit, 0
	for n := num / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.2f %cB", float64(num)/float64(div), "KMGTPE"[exp])
}
