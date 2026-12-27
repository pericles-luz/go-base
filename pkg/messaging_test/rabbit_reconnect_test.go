package messaging_test

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pericles-luz/go-base/pkg/messaging"
	"github.com/pericles-luz/go-base/pkg/utils"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

// droppableProxy fica entre o cliente e o RabbitMQ para o teste poder derrubar a conexão.
type droppableProxy struct {
	listener net.Listener
	target   string
	mtx      sync.Mutex
	conns    []net.Conn
}

func newDroppableProxy(t *testing.T, target string) *droppableProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	proxy := &droppableProxy{listener: listener, target: target}
	t.Cleanup(func() {
		listener.Close()
		proxy.drop()
	})
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			proxy.mtx.Lock()
			proxy.conns = append(proxy.conns, client, server)
			proxy.mtx.Unlock()
			go io.Copy(server, client)
			go io.Copy(client, server)
		}
	}()
	return proxy
}

func (p *droppableProxy) drop() {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	for _, conn := range p.conns {
		conn.Close()
	}
	p.conns = nil
}

// Precisa de um RabbitMQ sem TLS em RABBIT_TEST_DSN, por exemplo
// amqp://guest:guest@127.0.0.1:5672/. Sem ele, o teste é pulado.
func testConsumeAfterDrop(t *testing.T, consume func(*messaging.Rabbit, string, func(amqp.Delivery)) error) {
	dsn := os.Getenv("RABBIT_TEST_DSN")
	if dsn == "" {
		t.Skip("RABBIT_TEST_DSN não definido")
	}
	address, err := url.Parse(dsn)
	require.NoError(t, err)

	direct, err := amqp.Dial(dsn)
	require.NoError(t, err)
	defer direct.Close()
	ch, err := direct.Channel()
	require.NoError(t, err)
	queue := fmt.Sprintf("teste.reconexao.%d", time.Now().UnixNano())
	_, err = ch.QueueDeclare(queue, true, false, false, false, nil)
	require.NoError(t, err)
	defer ch.QueueDelete(queue, false, false, false)

	proxy := newDroppableProxy(t, address.Host)
	address.Host = proxy.listener.Addr().String()
	// o arquivo precisa ficar em config/, único lugar onde a biblioteca procura
	config := strings.ReplaceAll(queue, ".", "-")
	path := filepath.Join(utils.GetBaseDirectory("config"), config+".json")
	t.Cleanup(func() { os.Remove(path) })
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"dsn":%q}`, address.String())), 0600))

	rabbit := messaging.NewRabbit(config)
	require.Eventually(t, rabbit.IsConnected, 10*time.Second, 50*time.Millisecond)
	received := make(chan string, 10)
	finished := make(chan error, 1)
	go func() {
		finished <- consume(rabbit, queue, func(d amqp.Delivery) {
			received <- string(d.Body)
			d.Ack(false)
		})
	}()
	publish := func(body string) {
		require.NoError(t, ch.Publish("", queue, false, false, amqp.Publishing{Body: []byte(body)}))
	}
	// A confirmação pode se perder na queda, e o RabbitMQ entrega de novo: mensagem já lida é ignorada.
	seen := map[string]bool{}
	expect := func(body string) {
		timeout := time.After(20 * time.Second)
		for {
			select {
			case got := <-received:
				if got != body && seen[got] {
					continue
				}
				require.Equal(t, body, got)
				seen[got] = true
				return
			case err := <-finished:
				t.Fatalf("o consumo terminou antes de receber %q: %v", body, err)
			case <-timeout:
				t.Fatalf("mensagem %q não foi lida", body)
			}
		}
	}

	publish("antes")
	expect("antes")
	for i := 1; i <= 2; i++ {
		proxy.drop()
		body := fmt.Sprintf("depois da queda %d", i)
		publish(body)
		expect(body)
		q, err := ch.QueueInspect(queue)
		require.NoError(t, err)
		require.Equal(t, 1, q.Consumers)
	}

	require.NoError(t, rabbit.Disconnect())
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("o consumo não terminou depois do Disconnect")
	}
}

func TestConsumeMustResumeAfterConnectionLoss(t *testing.T) {
	t.Parallel()
	testConsumeAfterDrop(t, (*messaging.Rabbit).Consume)
}

func TestConsumeResilientMustResumeAfterConnectionLoss(t *testing.T) {
	t.Parallel()
	testConsumeAfterDrop(t, (*messaging.Rabbit).ConsumeResilient)
}
