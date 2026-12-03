package modgearman

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	time "time"

	g2runtime "github.com/appscode/g2/pkg/runtime"
	libworker "github.com/appscode/g2/worker"
)

var resultChannel chan bool

const (
	testPort = "54730"
	testHost = "127.0.0.1"
)

func TestRetireWorkersUnderPressure(t *testing.T) {
	for _, testCase := range []struct {
		name string
		cfg  config
	}{
		{"load", config{loadLimit1: 1}},
		{"memory", config{memLimit: 80}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := testCase.cfg
			cfg.minWorker, cfg.maxWorker, cfg.sinkRate = 2, 5, 2
			pool := &mainWorker{
				cfg: &cfg, workerMapLock: new(sync.RWMutex), workerMap: make(map[string]*worker),
				activeWorkers: 5, min1: 2, memTotal: 100, memFree: 20,
			}
			// Leave retiring workers registered to simulate jobs spanning several ticks.
			for i := range cfg.maxWorker {
				wrk := &worker{}
				wrk.activeJobs.Store(1)
				pool.workerMap[fmt.Sprint(i)] = wrk
			}
			for tick, want := range []int{2, 3, 3} {
				if reason := pool.adjustWorkers(); reason == "" {
					t.Fatal("expected a resource limit")
				}
				stopping := 0
				for _, wrk := range pool.workerMap {
					if wrk.stopping.Load() {
						stopping++
					}
				}
				if stopping != want {
					t.Fatalf("tick %d: %d retiring, want %d", tick, stopping, want)
				}
			}
		})
	}
}

func BenchmarkJobs(b *testing.B) {
	// prepare benchmark
	b.StopTimer()
	resultChannel = make(chan bool, b.N)
	resultsTotal := 0
	cfg := config{
		server:     []string{testHost + ":" + testPort},
		key:        "testkey",
		encryption: true,
		hosts:      true,
		minWorker:  1,
		maxWorker:  1,
		jobTimeout: 10,
		debug:      0,
	}
	cfg.setDefaultValues()
	cfg.debug = -1
	disableLogging()
	cmd := exec.Command(
		"gearmand",
		"--port", testPort,
		"--listen", testHost,
		"--backlog", "512",
		"--threads", "0",
		"--log-file", "stderr",
		"--verbose", "DEBUG",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		b.Skipf("skipping test, could not start gearmand: %s.", err.Error())
	}
	defer cmd.Process.Kill()
	time.Sleep(1 * time.Second)

	key := getKey(&cfg)
	myCipher = createCipher(key, cfg.encryption)
	testData := fmt.Sprintf(
		"type=host\nresult_queue=%s\nhost_name=%s\nstart_time=%f\ncore_time=%f\ncommand_line=%s\n",
		"results",
		"testhost",
		float64(time.Now().Unix()),
		float64(time.Now().Unix()),
		"/bin/pwd",
	)
	testJob := encodeBase64(encrypt([]byte(testData), true))

	sender, err := buildClient(testHost + ":" + testPort)
	if err != nil {
		b.Fatalf("failed to create client: %s", err.Error())
	}
	sender.ErrorHandler = func(err error) {
		b.Logf("gearman client error: %s", err.Error())
	}

	resultWorker := libworker.New(libworker.OneByOne)
	resultWorker.AddServer("tcp", testHost+":"+testPort)
	resultWorker.AddFunc("results", countResults, libworker.Unlimited)
	go resultWorker.Work()
	defer resultWorker.Close()

	workerMap := make(map[string]*worker)
	osSignalChannel := make(chan os.Signal, 1)
	go func() {
		mainLoop(&cfg, osSignalChannel, workerMap, 0)
	}()
	defer func() {
		osSignalChannel <- syscall.SIGINT
	}()
	time.Sleep(1 * time.Second)

	var sendError error
	b.StartTimer()
	go func() {
		for n := range b.N {
			// run e2e test
			ts := time.Now().Format(time.StampMicro)
			handle, err := sender.DoBg("host", testJob, g2runtime.JobNormal)
			if err != nil {
				sendError = fmt.Errorf("sending job %d of %d failed (local time: %s / %s | handle: %s): %w", n, b.N, ts, time.Now().Format(time.StampMicro), handle, err)
				b.Logf("%s", sendError.Error())
				close(resultChannel)

				break
			}
		}
	}()
	for range b.N {
		<-resultChannel
		resultsTotal++
	}
	b.StopTimer()
	sender.Close()
	cmd.Process.Kill()
	if sendError != nil {
		b.Log(stdout.String())
		b.Log(stderr.String())
		b.Fatalf("sending had errors (already logged)")
	}
}

func countResults(job libworker.Job) (result []byte, err error) {
	err = job.Err()
	if err != nil {
		return
	}
	resultChannel <- true
	result = []byte("")

	return
}
