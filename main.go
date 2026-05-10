package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed frontend/dist/index.html
var indexHTML embed.FS

//go:embed frontend/dist/assets
var assets embed.FS

var (
	version = "dev"
	commit  = "unknown"
)

var (
	flagPort       = flag.Int("p", 80, "port number")
	flagForeground = flag.Bool("foreground", false, "run in foreground")
	flagVerbose    = flag.Bool("verbose", false, "verbose logging")
	flagForce      = flag.Bool("f", false, "force shutdown")
)

const (
	defaultChannel = "channel"
)

type Server struct {
	mu               sync.RWMutex
	channels         map[string]*Channel
	users            map[string]*User
	wsClients        map[*websocket.Conn]*Client
	addr             string
	server           *http.Server
	closing          bool
	verbose          bool
	userCountChanged chan struct{}
}

type Channel struct {
	name    string
	clients map[*Client]bool
	mu      sync.RWMutex
}

type User struct {
	name      string
	channel   string
	connected bool
}

type Client struct {
	conn     *websocket.Conn
	username string
	channels map[string]bool
	server   *Server
	send     chan []byte
}

type WSMessage struct {
	Type      string   `json:"type"`
	Channel   string   `json:"channel,omitempty"`
	Username  string   `json:"username,omitempty"`
	Content   string   `json:"content,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
	Error     string   `json:"error,omitempty"`
	System    string   `json:"system,omitempty"`
	Key       string   `json:"key,omitempty"`
	Params    []string `json:"params,omitempty"`
	Close     string   `json:"close,omitempty"`
	Channels  []string `json:"channels,omitempty"`
	Users     []string `json:"users,omitempty"`
}

func sysMsg(key string, params ...string) WSMessage {
	return WSMessage{
		Type:   "system",
		Key:    key,
		Params: params,
	}
}

func newServer(port int, verbose bool) *Server {
	return &Server{
		channels:         make(map[string]*Channel),
		users:            make(map[string]*User),
		wsClients:        make(map[*websocket.Conn]*Client),
		addr:             fmt.Sprintf(":%d", port),
		verbose:          verbose,
		userCountChanged: make(chan struct{}, 1),
	}
}

func (s *Server) getOrCreateChannel(name string) *Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.channels[name]; ok {
		return ch
	}
	ch := &Channel{name: name, clients: make(map[*Client]bool)}
	s.channels[name] = ch
	return ch
}

func (s *Server) removeChannel(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.channels[name]; ok {
		ch.mu.RLock()
		if len(ch.clients) == 0 {
			delete(s.channels, name)
		}
		ch.mu.RUnlock()
	}
}

func (s *Server) broadcastToChannel(channel string, msg WSMessage) {
	s.mu.RLock()
	ch, ok := s.channels[channel]
	s.mu.RUnlock()
	if !ok {
		return
	}

	data, _ := json.Marshal(msg)
	ch.mu.RLock()
	clients := make([]*Client, 0, len(ch.clients))
	for client := range ch.clients {
		clients = append(clients, client)
	}
	ch.mu.RUnlock()

	for _, client := range clients {
		select {
		case client.send <- data:
		default:
		}
	}
}

func (s *Server) broadcastToAll(msg WSMessage) {
	data, _ := json.Marshal(msg)
	s.mu.RLock()
	for _, client := range s.wsClients {
		select {
		case client.send <- data:
		default:
		}
	}
	s.mu.RUnlock()
}

func (s *Server) getChannelUsers(channel string) []string {
	s.mu.RLock()
	ch, ok := s.channels[channel]
	s.mu.RUnlock()
	if !ok {
		return nil
	}
	ch.mu.RLock()
	users := make([]string, 0, len(ch.clients))
	for client := range ch.clients {
		if client.username != "" {
			users = append(users, client.username)
		}
	}
	ch.mu.RUnlock()
	return users
}

func (s *Server) broadcastUsersToChannel(channel string) {
	users := s.getChannelUsers(channel)
	if users == nil {
		return
	}
	s.broadcastToChannel(channel, WSMessage{
		Type:    "users",
		Channel: channel,
		Users:   users,
	})
}

func (s *Server) shutdown() {
	if s.verbose {
		log.Println("Server shutting down...")
	}
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()

	closeMsg := WSMessage{
		Type: "close",
		Key:  "server_closing",
	}
	data := mustMarshal(closeMsg)

	s.mu.RLock()
	for _, client := range s.wsClients {
		client.send <- data
		client.conn.Close()
	}
	s.mu.RUnlock()

	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.server.Shutdown(ctx)
	}
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		if s.verbose {
			log.Printf("WebSocket upgrade error: %v", err)
		}
		return
	}

	conn.SetReadLimit(512 * 1024)

	client := &Client{
		conn:   conn,
		server: s,
		send:   make(chan []byte, 256),
	}

	s.mu.Lock()
	s.wsClients[conn] = client
	s.mu.Unlock()

	go client.writePump()
	client.readPump()
}

func (c *Client) readPump() {
	defer func() {
		c.handleLeave()
		c.server.mu.Lock()
		delete(c.server.wsClients, c.conn)
		c.server.mu.Unlock()
		c.conn.Close()
	}()

	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				if c.server.verbose {
					log.Printf("WebSocket error: %v", err)
				}
			}
			break
		}

		var m WSMessage
		if err := json.Unmarshal(msg, &m); err != nil {
			continue
		}

		switch m.Type {
		case "join":
			c.handleJoin(m.Channel, m.Username)
		case "message":
			c.handleMessage(m.Channel, m.Content)
		case "leave":
			if m.Channel != "" {
				c.handleLeaveChannel(m.Channel)
			} else {
				c.handleLeave()
			}
		case "channels":
			c.sendChannels()
		case "users":
			c.sendUsers(m.Channel)
		}
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(54 * time.Second)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Client) handleJoin(channel, username string) {
	if username == "" || !validUsername.MatchString(username) {
		c.send <- mustMarshal(WSMessage{Type: "error", Error: "username must be 1-20 chars: letters, digits, Chinese, hyphens, underscores"})
		return
	}
	if channel == "" || !validChannelName.MatchString(channel) {
		c.send <- mustMarshal(WSMessage{Type: "error", Error: "channel must be 1-32 chars: letters, digits, hyphens, underscores"})
		return
	}

	c.server.mu.Lock()
	_, exists := c.server.users[username]
	if exists && c.username == "" {
		c.server.mu.Unlock()
		c.send <- mustMarshal(WSMessage{Type: "error", Error: "username already taken"})
		return
	}

	if c.username != "" {
		delete(c.server.users, c.username)
	}

	c.username = username
	if c.channels == nil {
		c.channels = make(map[string]bool)
	}
	c.channels[channel] = true
	c.server.users[username] = &User{name: username, channel: channel, connected: true}
	c.server.mu.Unlock()

	ch := c.server.getOrCreateChannel(channel)
	ch.mu.Lock()
	ch.clients[c] = true
	ch.mu.Unlock()

	c.send <- mustMarshal(sysMsg("joined_channel", channel))
	c.server.broadcastToChannel(channel, sysMsg("user_joined", username))

	c.sendChannels()
	c.server.broadcastUsersToChannel(channel)
}

func (c *Client) handleMessage(channel, content string) {
	if c.username == "" || channel == "" || !c.channels[channel] {
		return
	}

	c.server.broadcastToChannel(channel, WSMessage{
		Type:      "message",
		Channel:   channel,
		Username:  c.username,
		Content:   content,
		Timestamp: time.Now().Format(time.RFC3339),
	})
}

func (c *Client) handleLeave() {
	if c.username == "" {
		return
	}

	username := c.username
	var joinedChannels []string

	c.server.mu.Lock()
	delete(c.server.users, username)
	for ch := range c.channels {
		joinedChannels = append(joinedChannels, ch)
		if channel, ok := c.server.channels[ch]; ok {
			channel.mu.Lock()
			delete(channel.clients, c)
			channel.mu.Unlock()
		}
	}
	c.server.mu.Unlock()

	for _, ch := range joinedChannels {
		c.server.broadcastToChannel(ch, sysMsg("user_left", username))
		c.server.broadcastUsersToChannel(ch)
	}

	c.username = ""
	c.channels = nil

	select {
	case c.server.userCountChanged <- struct{}{}:
	default:
	}
}

func (c *Client) handleLeaveChannel(channel string) {
	if c.username == "" || channel == "" || channel == defaultChannel {
		return
	}

	if ch, ok := c.server.channels[channel]; ok {
		ch.mu.Lock()
		delete(ch.clients, c)
		ch.mu.Unlock()
		c.server.broadcastToChannel(channel, sysMsg("user_left", c.username))
		c.server.broadcastUsersToChannel(channel)
	}

	delete(c.channels, channel)
}

func (c *Client) sendChannels() {
	c.server.mu.RLock()
	channels := make([]string, 0, len(c.server.channels))
	for name := range c.server.channels {
		channels = append(channels, name)
	}
	c.server.mu.RUnlock()

	c.send <- mustMarshal(WSMessage{
		Type:     "channels",
		Channels: channels,
	})
}

func (c *Client) sendUsers(channel string) {
	if channel == "" {
		return
	}
	users := c.server.getChannelUsers(channel)
	if users == nil {
		return
	}
	c.send <- mustMarshal(WSMessage{
		Type:    "users",
		Channel: channel,
		Users:   users,
	})
}

var (
	validChannelName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
	validUsername    = regexp.MustCompile(`^[\p{Han}a-zA-Z0-9][\p{Han}a-zA-Z0-9_-]{0,19}$`)
)

func mustMarshal(v interface{}) []byte {
	data, _ := json.Marshal(v)
	return data
}

func (s *Server) handleExit(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "true"
	channel := r.URL.Query().Get("channel")

	if channel != "" {
		s.mu.Lock()
		if ch, ok := s.channels[channel]; ok {
			ch.mu.RLock()
			count := len(ch.clients)
			ch.mu.RUnlock()
			if count == 0 || force {
				delete(s.channels, channel)
				w.Write([]byte(fmt.Sprintf("Channel @%s closed", channel)))
			} else {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(fmt.Sprintf("Channel @%s has users, cannot close", channel)))
			}
		}
		s.mu.Unlock()
		return
	}

	if force {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()

		s.mu.RLock()
		for _, client := range s.wsClients {
			client.conn.Close()
		}
		s.mu.RUnlock()

		go func() {
			time.Sleep(100 * time.Millisecond)
			if s.server != nil {
				s.server.Close()
			}
		}()
		w.Write([]byte("Server forced shutdown"))
		return
	}

	w.Write([]byte("Server will close when users leave"))

	s.broadcastToAll(sysMsg("server_closing_warn"))

	go func() {
		s.mu.RLock()
		if len(s.users) == 0 {
			s.mu.RUnlock()
			s.shutdownServer()
			return
		}
		s.mu.RUnlock()
		for range s.userCountChanged {
			s.mu.RLock()
			empty := len(s.users) == 0
			s.mu.RUnlock()
			if empty {
				s.shutdownServer()
				return
			}
		}
	}()
}

func (s *Server) shutdownServer() {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	s.mu.Unlock()

	if s.server != nil {
		s.server.Close()
	}
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/channels/")

	if r.Method == http.MethodPost {
		if name == "" || !validChannelName.MatchString(name) {
			if name != "" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte("invalid channel name: must be 1-32 chars (letters, digits, hyphens, underscores)"))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if _, exists := s.channels[name]; !exists {
			s.channels[name] = &Channel{name: name, clients: make(map[*Client]bool)}
			s.mu.Unlock()

			s.broadcastToChannel("channel", sysMsg("channel_created", name))
			w.Write([]byte(fmt.Sprintf("Channel @%s created", name)))

			s.mu.RLock()
			allChannels := make([]string, 0, len(s.channels))
			for chName := range s.channels {
				allChannels = append(allChannels, chName)
			}
			s.mu.RUnlock()
			s.broadcastToAll(WSMessage{
				Type:     "channels",
				Channels: allChannels,
			})
		} else {
			s.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(fmt.Sprintf("Channel @%s already exists", name)))
		}
		return
	}

	if r.Method == http.MethodDelete {
		if name == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if ch, ok := s.channels[name]; ok {
			ch.mu.RLock()
			if len(ch.clients) == 0 {
				delete(s.channels, name)
				w.Write([]byte(fmt.Sprintf("Channel @%s deleted", name)))
			}
			ch.mu.RUnlock()
		}
		s.mu.Unlock()
		return
	}

	s.mu.RLock()
	channels := make([]string, 0, len(s.channels))
	for name := range s.channels {
		channels = append(channels, name)
	}
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"channels": channels,
		"users":    len(s.users),
	})
}

func (s *Server) start() error {
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		tmpl := template.Must(template.New("index").Parse(getIndexHTML()))
		tmpl.Execute(w, nil)
	})

	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/assets/")
		data, err := assets.ReadFile("frontend/dist/assets/" + path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		contentType := "text/plain"
		if strings.HasSuffix(path, ".js") {
			contentType = "application/javascript"
		} else if strings.HasSuffix(path, ".css") {
			contentType = "text/css"
		}
		w.Header().Set("Content-Type", contentType)
		w.Write(data)
	})

	mux.HandleFunc("/ws", s.handleWebSocket)
	mux.HandleFunc("/exit", s.handleExit)
	mux.HandleFunc("/channels/", s.handleChannels)

	s.server = &http.Server{
		Addr:    s.addr,
		Handler: mux,
	}

	if s.verbose {
		log.Printf("Starting server on %s", s.addr)
	}

	return s.server.ListenAndServe()
}

func getPidFilePath(port int) string {
	name := fmt.Sprintf("chatd-%d.pid", port)
	if runtime.GOOS == "windows" {
		if tempDir := os.Getenv("TEMP"); tempDir != "" {
			return filepath.Join(tempDir, name)
		}
		return ".\\" + name
	}
	return "/tmp/" + name
}

func writePidFile(port int, verbose bool) error {
	pid := os.Getpid()
	path := getPidFilePath(port)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%d", pid)
	if err != nil && verbose {
		log.Printf("Warning: failed to write PID file: %v", err)
	}
	return nil
}

func readPidFile(port int, verbose bool) (int, error) {
	path := getPidFilePath(port)
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

func deletePidFile(port int, verbose bool) {
	path := getPidFilePath(port)
	if err := os.Remove(path); err != nil && verbose {
		log.Printf("Warning: failed to delete PID file: %v", err)
	}
}

func sendExitRequest(port int, channel string, force bool) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/exit", port)
	if channel != "" {
		url += "?channel=" + channel
	}
	if force {
		if strings.Contains(url, "?") {
			url += "&force=true"
		} else {
			url += "?force=true"
		}
	}

	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 2 * time.Second,
	}
	resp, err := client.Post(url, "application/json", nil)
	if err != nil {
		if force {
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	return nil
}

func sendExitToAll(basePort int, force bool) {
	var pattern string
	if runtime.GOOS == "windows" {
		tempDir := os.Getenv("TEMP")
		if tempDir == "" {
			tempDir = "."
		}
		pattern = filepath.Join(tempDir, "chatd-*.pid")
	} else {
		pattern = "/tmp/chatd-*.pid"
	}

	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		fmt.Println("No chatd instances found")
		os.Exit(1)
	}

	fmt.Println("Scanning for chatd instances...")
	found := false
	for _, match := range matches {
		stem := filepath.Base(match)
		stem = strings.TrimPrefix(stem, "chatd-")
		stem = strings.TrimSuffix(stem, ".pid")
		p, err := strconv.Atoi(stem)
		if err != nil {
			continue
		}

		url := fmt.Sprintf("http://localhost:%d/exit", p)
		if force {
			url += "?force=true"
		}
		client := &http.Client{Timeout: 1 * time.Second}
		resp, err := client.Post(url, "application/json", nil)
		if err == nil {
			resp.Body.Close()
			fmt.Printf("chatd on port %d closed\n", p)
			found = true
		}
	}
	if !found {
		fmt.Println("No chatd instances found")
		os.Exit(1)
	}
}

func isRunning(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func sendCreateChannelRequest(port int, name string) error {
	url := fmt.Sprintf("http://127.0.0.1:%d/channels/%s", port, name)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(url, "application/json", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server responded: %s", resp.Status)
	}
	fmt.Printf("Channel @%s created\n", name)
	return nil
}

func getIndexHTML() string {
	data, err := indexHTML.ReadFile("frontend/dist/index.html")
	if err != nil {
		return ""
	}
	return string(data)
}

func versionString() string {
	return fmt.Sprintf("chatd %s-%s %s-%s", version, commit, runtime.GOOS, runtime.GOARCH)
}

func printVersion() {
	fmt.Println(versionString())
}

func printHelp() {
	fmt.Println(versionString())
	fmt.Println("single-file LAN web chat service")
	fmt.Println("https://github.com/FBIKdot/chatd MIT License")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  chatd [options]               Start server (default: @channel, background)")
	fmt.Println("  chatd [options] @ch1 @ch2     Create channels (auto-detect running instance)")
	fmt.Println("  chatd exit [options]          Shutdown")
	fmt.Println()
	fmt.Println("Start Options:")
	fmt.Println("  -p, --port N          Port number (default 80)")
	fmt.Println("  --foreground          Run in foreground (blocking)")
	fmt.Println("  --verbose             Log to stderr")
	fmt.Println("  -v, --version         Show version and exit")
	fmt.Println("  -h, --help            Show this help")
	fmt.Println()
	fmt.Println("Exit Options:")
	fmt.Println("  exit                  Graceful shutdown (wait for users to leave)")
	fmt.Println("  exit -f, --force      Force shutdown immediately")
	fmt.Println("  exit -a, --all        Scan and close all instances via PID files")
	fmt.Println("  exit -a -f            Force close all instances")
	fmt.Println("  exit @channel         Close a specific channel")
	fmt.Println()
	fmt.Println("Examples:")
	fmt.Println("  chatd                     Start on port 80 with @channel")
	fmt.Println("  chatd -p 8080             Start on port 8080")
	fmt.Println("  chatd -p 8080 --verbose   Start with verbose logging")
	fmt.Println("  chatd @games @random      Create channels (add to running instance)")
	fmt.Println("  chatd exit                Graceful shutdown")
	fmt.Println("  chatd exit -f             Force shutdown")
	fmt.Println("  chatd exit -a             Close all instances")
}

func main() {
	for _, a := range os.Args[1:] {
		if a == "-h" || a == "--help" {
			printHelp()
			os.Exit(0)
		}
		if a == "-v" || a == "--version" {
			printVersion()
			os.Exit(0)
		}
	}

	flag.Parse()

	isExitCmd := len(flag.Args()) > 0 && flag.Args()[0] == "exit"

	if isExitCmd {
		port := *flagPort
		force := *flagForce
		channel := ""
		all := false

		args := flag.Args()[1:]
		for i, arg := range args {
			if arg == "-p" && i+1 < len(args) {
				if v, err := strconv.Atoi(args[i+1]); err == nil {
					port = v
				}
			} else if arg == "-f" || arg == "--force" {
				force = true
			} else if arg == "-a" || arg == "--all" {
				all = true
			} else if strings.HasPrefix(arg, "@") {
				channel = strings.TrimPrefix(arg, "@")
			}
		}

		if all {
			sendExitToAll(port, force)
			return
		}

		err := sendExitRequest(port, channel, force)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to send exit request: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Exit request sent")
		return
	}

	var channels []string
	channelSet := make(map[string]bool)
	skipArgs := make(map[string]bool)

	port := *flagPort
	for i, arg := range flag.Args() {
		if arg == "-p" && i+1 < len(flag.Args()) {
			if v, err := strconv.Atoi(flag.Args()[i+1]); err == nil {
				port = v
				skipArgs[flag.Args()[i+1]] = true
			}
		}
		if strings.HasPrefix(arg, "-p=") {
			if v, err := strconv.Atoi(strings.TrimPrefix(arg, "-p=")); err == nil {
				port = v
			}
		}
	}

	for _, arg := range flag.Args() {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if skipArgs[arg] {
			continue
		}
		if !strings.HasPrefix(arg, "@") {
			fmt.Fprintf(os.Stderr, "Invalid argument: %s (use @name for channels, or see --help)\n", arg)
			continue
		}
		ch := strings.TrimPrefix(arg, "@")
		if ch != "" && !channelSet[ch] {
			channels = append(channels, ch)
			channelSet[ch] = true
		}
	}

	if len(channels) == 0 {
		channels = []string{defaultChannel}
	}

	if isRunning(port) {
		for _, ch := range channels {
			if ch == defaultChannel {
				continue
			}
			if err := sendCreateChannelRequest(port, ch); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to create @%s: %v\n", ch, err)
			}
		}
		return
	}

	if !*flagForeground {
		if runtime.GOOS == "windows" {
			execPath, _ := os.Executable()
			allArgs := []string{execPath, "--foreground"}
			for _, a := range os.Args[1:] {
				allArgs = append(allArgs, a)
			}
			os.StartProcess(execPath, allArgs, &os.ProcAttr{
				Files: []*os.File{nil, nil, nil},
			})
			os.Exit(0)
		}
		ready := make(chan struct{})
		go runServer(channels, port, ready)
		<-ready
		os.Exit(0)
	}
	runServer(channels, port, nil)
}

func runServer(channels []string, port int, ready chan struct{}) {
	html := getIndexHTML()
	if html == "" {
		fmt.Fprintf(os.Stderr, "Error: frontend not built. Run 'cd frontend && pnpm build' first.\n")
		os.Exit(1)
	}

	verbose := *flagVerbose

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: port %d is in use\n", port)
		os.Exit(1)
	}
	ln.Close()

	if ready != nil {
		close(ready)
	}

	if isRunning(port) {
		fmt.Fprintf(os.Stderr, "Error: chatd is already running on port %d\n", port)
		os.Exit(1)
	}

	writePidFile(port, verbose)

	s := newServer(port, verbose)
	for _, ch := range channels {
		s.getOrCreateChannel(ch)
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, os.Kill)
		<-sigCh
		s.shutdown()
		deletePidFile(port, verbose)
	}()

	if err := s.start(); err != nil && err != http.ErrServerClosed {
		if verbose {
			log.Printf("Server error: %v", err)
		}
	}

	deletePidFile(port, verbose)
}
