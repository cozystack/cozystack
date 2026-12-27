// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

const (
	rabbitmqContainer = "rabbitmq"
	rabbitmqDataDir   = "/var/lib/rabbitmq/mnesia"
	// rabbitmqMarkerFile lies in the root of a broker's volume and names the
	// backup the volume was snapshotted for. A CSI driver may hand out an empty
	// volume for a snapshot without an error, and a broker starts on it cleanly.
	rabbitmqMarkerFile = ".cozystack-backup"

	// rabbitmqArmTimeout bounds the preparation, during which clients work. It
	// starts an Erlang VM next to every broker, which is slow on a small one.
	rabbitmqArmTimeout = 2 * time.Minute
	// rabbitmqReleaseTimeout bounds opening the brokers. Past it they open by
	// themselves.
	rabbitmqReleaseTimeout = 30 * time.Second
)

// podExecutor runs a command in the rabbitmq container of a Pod until it ends
// or ctx does.
type podExecutor func(ctx context.Context, namespace, pod string, stdin io.Reader, stdout io.Writer, command ...string) error

func newPodExecutor(cfg *rest.Config, clientset kubernetes.Interface) podExecutor {
	return func(ctx context.Context, namespace, pod string, stdin io.Reader, stdout io.Writer, command ...string) error {
		req := clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: rabbitmqContainer, Command: command, Stdin: stdin != nil, Stdout: true, Stderr: true,
			}, clientgoscheme.ParameterCodec)
		exec, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
		if err != nil {
			return err
		}
		var stderr bytes.Buffer
		if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: &stderr}); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
}

// rabbitmqCommandTimeout bounds one command in a broker. rabbitmqctl alone takes
// up to half a minute to start in a broker with little CPU.
const rabbitmqCommandTimeout = time.Minute

// output runs a command and returns what it wrote to its standard output. One
// that hangs would hold up the jobs of every other application, so its time is
// limited.
func (e podExecutor) output(ctx context.Context, namespace, pod string, stdin io.Reader, command ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rabbitmqCommandTimeout)
	defer cancel()
	var stdout bytes.Buffer
	err := e(ctx, namespace, pod, stdin, &stdout, command...)
	return stdout.String(), err
}

// rabbitmqQuietExpr leaves a process in the broker that waits for the "go" file,
// then keeps clients out until the "release" file or its own deadline, and
// reports how that ended in the "end" file. It runs in the broker, so the broker
// opens again even if the driver does not live to ask for it.
//
// A connection that is still being set up when the listeners are suspended is
// not on the list yet and would go on writing, so the list has to stay empty
// for a while before the broker counts as closed, and is checked again at the
// end.
//
// It is registered under a name so that a second one is refused: the first, left
// by a driver that died, would open the broker in the middle of the second's
// pause.
//
// Arguments: the prefix of the files, the deadlines in milliseconds.
const rabbitmqQuietExpr = `undefined = whereis(cozystack_quiet), register(cozystack_quiet, spawn(fun() ->
  F = fun(N) -> "%[1]s." ++ N end,
  Now = fun() -> erlang:monotonic_time(millisecond) end,
  Await = fun A(N, Till) -> case filelib:is_file(F(N)) of true -> true; false ->
    case Now() >= Till of true -> false; false -> timer:sleep(50), A(N, Till) end end end,
  Open = fun() -> length(rabbit_networking:local_connections()) + length(rabbit_direct:list_local()) end,
  Drain = fun D(0, _) -> ok; D(Left, Till) -> case Open() of 0 -> timer:sleep(50), D(Left - 1, Till);
    _ -> case Now() < Till of false -> exit(clients_still_connected); true ->
      rabbit_networking:close_connections(rabbit_networking:local_connections(), "backup in progress"),
      timer:sleep(50), D(5, Till) end end end,
  case Await("go", Now() + %[2]d) of false -> ok; true ->
    T0 = Now(), Till = T0 + %[3]d,
    R = case filelib:is_file(F("release")) of true -> "called off"; false -> try
      rabbit_maintenance:suspend_all_client_listeners(),
      Drain(5, Till),
      ok = file:write_file(F("closed"), "closed"),
      case Await("release", Till) of
        false -> "timeout";
        true -> case Open() of 0 -> "released"; N -> io_lib:format("~b connections got in", [N]) end
      end
    catch C:E -> io_lib:format("~0p:~0p", [C, E])
    after rabbit_maintenance:resume_all_client_listeners() end end,
    file:write_file(F("tmp"), io_lib:format("~s after ~b ms", [R, Now() - T0])),
    file:rename(F("tmp"), F("end"))
  end end)).`

const (
	rabbitmqMarkScript = `set -e; printf %s "$2" > "$1"; sync -f "$1"`

	// rabbitmqSessionScript takes the driver's orders on its standard input and
	// answers each with a line. It is started before the pause, because every new
	// command costs clients part of a second. When the input ends, on the
	// driver's word or because the driver is gone, it lets clients in and prints
	// how the pause ended.
	//
	// "go" goes with "release" for a broker that was prepared and never closed: it
	// would wait for it. It finds "release" already there and disconnects no one.
	rabbitmqSessionScript = `f=$1; n=0
wait_for() { until [ -e "$f.$1" ] || [ -e "$f.end" ]; do n=$((n+1)); [ $n -lt 6000 ] || exit 1; sleep 0.05; done; }
echo ready
while read -r order; do
  case "$order" in
    close) touch "$f.go"; wait_for closed; [ ! -e "$f.end" ] || break; echo closed ;;
    sync) sync -f "$2" || break; echo synced ;;
    *) break ;;
  esac
done
touch "$f.release" "$f.go"; wait_for end; cat "$f.end"; echo; rm -f "$f".*`
)

// rabbitmqQuiet is one interval without clients on every broker of a cluster.
type rabbitmqQuiet struct {
	exec      podExecutor
	namespace string
	pods      []string
	// token keeps the files of one run apart from those of another.
	token string
	limit time.Duration
}

// snapshot marks the volumes, keeps clients out of every broker, runs cut, and
// lets clients in again whatever the outcome. A nil error means that no client
// was connected from before cut started until after it returned.
func (q rabbitmqQuiet) snapshot(ctx context.Context, markers []string, cut func(context.Context) error) (err error) {
	files := "/tmp/cozystack-quiet-" + q.token
	arm, cancel := context.WithTimeout(ctx, rabbitmqArmTimeout)
	defer cancel()
	// Synced once before the pause to leave little to sync during it.
	if err := q.each(arm, func(ctx context.Context, i int) error {
		_, err := q.exec.output(ctx, q.namespace, q.pods[i], nil, "sh", "-c", rabbitmqMarkScript, "sh", rabbitmqDataDir+"/"+rabbitmqMarkerFile, markers[i])
		return err
	}); err != nil {
		return fmt.Errorf("mark the volumes: %w", err)
	}
	expr := fmt.Sprintf(rabbitmqQuietExpr, files, (2 * rabbitmqArmTimeout).Milliseconds(), q.limit.Milliseconds())
	armErr := q.each(arm, func(ctx context.Context, i int) error {
		_, err := q.exec.output(ctx, q.namespace, q.pods[i], nil, "rabbitmqctl", "-q", "eval", expr)
		return err
	})

	// Not ctx: the brokers are to be opened when that is over.
	sessions := make([]*brokerSession, len(q.pods))
	life, cancel := context.WithTimeout(context.WithoutCancel(ctx), rabbitmqArmTimeout+q.limit+rabbitmqReleaseTimeout)
	defer cancel()
	for i, pod := range q.pods {
		sessions[i] = q.exec.session(life, q.namespace, pod, "sh", "-c", rabbitmqSessionScript, "sh", files, rabbitmqDataDir)
	}
	defer func() {
		release, cancel := context.WithTimeout(life, rabbitmqReleaseTimeout)
		defer cancel()
		if rerr := q.each(release, func(ctx context.Context, i int) error { return sessions[i].release(ctx) }); err == nil {
			err = rerr
		}
	}()
	if armErr != nil {
		return fmt.Errorf("prepare the brokers: %w", armErr)
	}
	if err := q.each(arm, func(ctx context.Context, i int) error { return sessions[i].expect(ctx, "ready") }); err != nil {
		return fmt.Errorf("prepare the brokers: %w", err)
	}

	window, cancel := context.WithTimeout(ctx, q.limit)
	defer cancel()
	if err := q.each(window, func(ctx context.Context, i int) error { return sessions[i].order(ctx, "close", "closed") }); err != nil {
		return fmt.Errorf("disconnect the clients: %w", err)
	}
	// Only once every broker is closed: a client of one publishes to queues of
	// another. A classic queue confirms messages before they reach the disk, and
	// a snapshot without the sync would lose them.
	if err := q.each(window, func(ctx context.Context, i int) error { return sessions[i].order(ctx, "sync", "synced") }); err != nil {
		return fmt.Errorf("sync the volumes: %w", err)
	}
	return cut(window)
}

// each runs fn for every broker at once and joins the errors.
func (q rabbitmqQuiet) each(ctx context.Context, fn func(ctx context.Context, i int) error) error {
	return inParallel(ctx, len(q.pods), func(ctx context.Context, i int) error {
		if err := fn(ctx, i); err != nil {
			return fmt.Errorf("%s: %w", q.pods[i], err)
		}
		return nil
	})
}

// brokerSession is a command left running in a broker, which is spoken to line
// by line.
type brokerSession struct {
	stdin io.WriteCloser
	lines chan string
	// err is set before lines is closed.
	err error
}

func (e podExecutor) session(ctx context.Context, namespace, pod string, command ...string) *brokerSession {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &brokerSession{stdin: inW, lines: make(chan string, 8)}
	done := make(chan error, 1)
	go func() {
		err := e(ctx, namespace, pod, inR, outW, command...)
		_ = inR.CloseWithError(io.ErrClosedPipe)
		_ = outW.Close()
		done <- err
	}()
	go func() {
		for scanner := bufio.NewScanner(outR); scanner.Scan(); {
			s.lines <- scanner.Text()
		}
		_ = outR.Close()
		s.err = <-done
		close(s.lines)
	}()
	return s
}

func (s *brokerSession) next(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case line, ok := <-s.lines:
		if !ok && s.err != nil {
			return "", s.err
		}
		if !ok {
			return "", errors.New("the connection to the broker ended")
		}
		return line, nil
	}
}

func (s *brokerSession) expect(ctx context.Context, want string) error {
	line, err := s.next(ctx)
	if err == nil && line != want {
		err = fmt.Errorf("the broker answered %q instead of %q", line, want)
	}
	return err
}

func (s *brokerSession) order(ctx context.Context, order, want string) error {
	// Blocks only if the command does not read, and then until it ends.
	written := make(chan error, 1)
	go func() { _, err := io.WriteString(s.stdin, order+"\n"); written <- err }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-written:
		if err != nil {
			return err
		}
	}
	return s.expect(ctx, want)
}

// release lets clients in and tells whether they were kept out until then.
func (s *brokerSession) release(ctx context.Context) error {
	_ = s.stdin.Close()
	last := ""
	for {
		line, err := s.next(ctx)
		if err != nil {
			if strings.HasPrefix(last, "released ") {
				getLogger(ctx).Info("RabbitMQ clients were kept out", "result", last)
				return nil
			}
			return fmt.Errorf("clients were not kept out until the end: %q: %w", last, err)
		}
		if line != "" {
			last = line
		}
	}
}

func inParallel(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { errs[i] = fn(ctx, i) })
	}
	wg.Wait()
	return errors.Join(errs...)
}
