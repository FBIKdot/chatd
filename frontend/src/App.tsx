import { Component, createSignal, createEffect, createMemo, onCleanup, For, Show } from 'solid-js';
import { createStore } from 'solid-js/store';

type Locale = 'zh' | 'en';

interface Message {
  type: 'message' | 'system';
  username?: string;
  content?: string;
  system?: string;
  key?: string;
  params?: string[];
  timestamp?: string;
  channel?: string;
}

interface MessageGroup {
  username: string;
  timestamp: string;
  messages: { content: string; timestamp?: string }[];
}

type RenderItem =
  | { kind: 'system'; msg: Message }
  | { kind: 'group'; group: MessageGroup };

interface AppState {
  username: string;
  channel: string;
  joined: boolean;
  messages: Record<string, Message[]>;
  channels: string[];
  joinedChannels: string[];
  channelUsers: Record<string, string[]>;
  ws: WebSocket | null;
  locale: Locale;
}

const ui: Record<Locale, Record<string, string>> = {
  zh: {
    enterUsername: '输入用户名',
    join: '加入',
    connecting: '连接中...',
    channels: '频道',
    members: '成员',
    exitChannel: '退出',
    downloadHistory: '下载记录',
    inputMessage: '输入消息...',
    send: '发送',
    onlineMembersPrefix: '当前在线成员：',
    none: '无',
  },
  en: {
    enterUsername: 'Enter username',
    join: 'Join',
    connecting: 'Connecting...',
    channels: 'Channels',
    members: 'Members',
    exitChannel: 'Exit',
    downloadHistory: 'Download',
    inputMessage: 'Type a message...',
    send: 'Send',
    onlineMembersPrefix: 'Online members: ',
    none: 'None',
  },
};

const sysMsg: Record<string, Record<Locale, string>> = {
  joined_channel: { zh: '已加入 @{0}', en: 'Joined @{0}' },
  user_joined: { zh: '{0} 加入频道', en: '{0} joined the channel' },
  user_left: { zh: '{0} 离开频道', en: '{0} left the channel' },
  channel_created: { zh: '新频道 @{0} 已创建', en: 'New channel @{0} created' },
  server_closing: { zh: '服务即将关闭', en: 'Server is shutting down...' },
  server_closing_warn: { zh: '服务器即将关闭，请各位自行退出。注意自行保存聊天记录', en: 'Server will close soon. Please save your chat history.' },
  connection_lost: { zh: '连接已断开', en: 'Connection lost' },
  connection_closed: { zh: '连接已关闭', en: 'Connection closed' },
};

function tSystem(locale: Locale, key: string, params?: string[]): string {
  const table = sysMsg[key];
  if (!table) return key;
  let text = table[locale] || table.en || key;
  if (params) {
    params.forEach((p, i) => {
      text = text.replace(`{${i}}`, p);
    });
  }
  return text;
}

function detectLocale(): Locale {
  const stored = localStorage.getItem('chatd-locale');
  if (stored === 'en' || stored === 'zh') return stored;
  if (navigator.language.startsWith('zh')) return 'zh';
  return 'en';
}

function buildGroups(msgs: Message[]): RenderItem[] {
  const result: RenderItem[] = [];
  let group: MessageGroup | null = null;
  const MERGE_WINDOW = 5 * 60 * 1000;

  for (const msg of msgs) {
    if (msg.type === 'system') {
      if (group) { result.push({ kind: 'group', group }); group = null; }
      result.push({ kind: 'system', msg });
      continue;
    }
    if (!msg.username || !msg.content) continue;

    if (!group) {
      group = { username: msg.username, timestamp: msg.timestamp || '', messages: [{ content: msg.content, timestamp: msg.timestamp }] };
      continue;
    }

    if (group.username === msg.username) {
      const lastTs = group.messages[group.messages.length - 1].timestamp;
      const lastTime = lastTs ? new Date(lastTs).getTime() : 0;
      const curTime = msg.timestamp ? new Date(msg.timestamp).getTime() : 0;
      if (curTime - lastTime <= MERGE_WINDOW) {
        group.messages.push({ content: msg.content, timestamp: msg.timestamp });
        continue;
      }
    }

    result.push({ kind: 'group', group });
    group = { username: msg.username, timestamp: msg.timestamp || '', messages: [{ content: msg.content, timestamp: msg.timestamp }] };
  }
  if (group) result.push({ kind: 'group', group });
  return result;
}

const App: Component = () => {
  const [state, setState] = createStore<AppState>({
    username: '',
    channel: 'channel',
    joined: false,
    messages: {},
    channels: ['channel'],
    joinedChannels: [],
    channelUsers: {},
    ws: null,
    locale: detectLocale(),
  });

  const [inputUsername, setInputUsername] = createSignal('');
  const [inputMessage, setInputMessage] = createSignal('');
  const [wsConnected, setWsConnected] = createSignal(false);
  let messagesEndRef: HTMLDivElement | undefined;
  let textareaRef: HTMLTextAreaElement | undefined;
  let ws: WebSocket | null = null;

  const t = (key: string) => ui[state.locale][key] || key;

  const toggleLocale = () => {
    const next: Locale = state.locale === 'zh' ? 'en' : 'zh';
    localStorage.setItem('chatd-locale', next);
    setState('locale', next);
  };

  const connectWebSocket = () => {
    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    ws = new WebSocket(`${protocol}//${window.location.host}/ws`);

    ws.onopen = () => {
      console.log('WebSocket connected');
      setWsConnected(true);
    };

    ws.onmessage = (event) => {
      try {
        const data = JSON.parse(event.data);

        if (data.type === 'system' && data.key === 'joined_channel') {
          const channelName = data.params?.[0] || '';
          if (channelName && !state.joinedChannels.includes(channelName)) {
            setState('joinedChannels', (chs) => [...chs, channelName]);
          }
          if (!state.joined) {
            setState('joined', true);
          }
          if (ws) ws.send(JSON.stringify({ type: 'channels' }));
          data.system = tSystem(state.locale, 'joined_channel', data.params);
        }

        if (data.type === 'system' && data.key && data.key !== 'joined_channel') {
          data.system = tSystem(state.locale, data.key, data.params);
        }

        if (data.type === 'message' || data.type === 'system') {
          const ch = data.channel || state.channel;
          if (state.joinedChannels.includes(ch)) {
            setState('messages', ch, (msgs) => [...(msgs || []), data]);
          }
        }
        if (data.type === 'channels') {
          const sorted = (data.channels || []).sort((a: string, b: string) => {
            if (a === 'channel') return -1;
            if (b === 'channel') return 1;
            return 0;
          });
          setState('channels', sorted);
        }
        if (data.type === 'users' && data.channel) {
          setState('channelUsers', data.channel, data.users || []);
        }
        if (data.type === 'error') {
          alert(data.error);
          setState('username', '');
        }
        if (data.type === 'close') {
          const ch = state.channel;
          setState('messages', ch, (msgs) => [...(msgs || []), { type: 'system', system: tSystem(state.locale, data.key || 'server_closing') }]);
        }
      } catch (e) {
        console.error('Failed to parse message:', e);
      }
    };

    ws.onclose = () => {
      console.log('WebSocket disconnected');
      setWsConnected(false);
      setState('ws', null);
      const ch = state.channel;
      setState('messages', ch, (msgs) => [...(msgs || []), { type: 'system', system: tSystem(state.locale, 'connection_lost') }]);
    };

    ws.onerror = (error) => {
      console.error('WebSocket error:', error);
    };

    setState('ws', ws);
  };

  const joinChannel = () => {
    const username = inputUsername().trim();
    if (!username || !ws || !wsConnected()) return;

    setState('username', username);

    ws.send(JSON.stringify({
      type: 'join',
      channel: 'channel',
      username: username,
    }));
  };

  const switchChannel = (ch: string) => {
    if (ch === state.channel) return;
    if (!state.joinedChannels.includes(ch)) {
      ws?.send(JSON.stringify({
        type: 'join',
        channel: ch,
        username: state.username,
      }));
    }
    ws?.send(JSON.stringify({
      type: 'users',
      channel: ch,
    }));
    setState('channel', ch);
  };

  const exitChannel = (ch: string) => {
    if (ch === 'channel') return;
    ws?.send(JSON.stringify({
      type: 'leave',
      channel: ch,
    }));
    ws?.send(JSON.stringify({
      type: 'users',
      channel: 'channel',
    }));
    setState('joinedChannels', (chs) => chs.filter(c => c !== ch));
    setState('channel', 'channel');
  };

  const autoResize = (el: HTMLTextAreaElement) => {
    el.style.height = 'auto';
    const lineHeight = parseInt(getComputedStyle(el).lineHeight) || 24;
    const maxHeight = lineHeight * 3 + 16;
    if (el.scrollHeight > maxHeight) {
      el.style.height = maxHeight + 'px';
      el.style.overflowY = 'auto';
    } else {
      el.style.height = el.scrollHeight + 'px';
      el.style.overflowY = 'hidden';
    }
  };

  const sendMessage = () => {
    const content = inputMessage().trim();
    if (!content || !ws || !wsConnected()) return;

    ws.send(JSON.stringify({
      type: 'message',
      channel: state.channel,
      content: content,
    }));

    setInputMessage('');
  };

  const handleKeyPress = (e: KeyboardEvent) => {
    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault();
      if (!state.joined) {
        joinChannel();
      } else {
        sendMessage();
      }
    }
  };

  const downloadHistory = () => {
    const msgs = state.messages[state.channel] || [];
    const lines = msgs.map((m) => {
      const ts = m.timestamp ? `[${m.timestamp}]` : '[]';
      if (m.type === 'message') {
        return `${ts} ${m.username}: ${m.content}`;
      }
      return `${ts} --- ${m.system || ''}`;
    });
    const blob = new Blob([lines.join('\n')], { type: 'text/plain' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `chat-${state.channel}-${new Date().toISOString().split('T')[0]}.txt`;
    a.click();
    URL.revokeObjectURL(url);
  };

  const items = createMemo(() => buildGroups(state.messages[state.channel] || []));

  connectWebSocket();

  createEffect(() => {
    const msgs = state.messages[state.channel];
    if (msgs?.length && messagesEndRef) {
      messagesEndRef.scrollIntoView({ behavior: 'smooth' });
    }
  });

  createEffect(() => {
    inputMessage();
    if (textareaRef) autoResize(textareaRef);
  });

  onCleanup(() => {
    if (ws) {
      ws.close();
    }
  });

  return (
    <div class="h-full flex flex-col bg-gray-900 text-gray-100">
      <Show when={!state.joined}>
        <div class="flex-1 flex items-center justify-center">
          <div class="bg-gray-800 p-8 rounded-lg shadow-lg w-80 relative">
            <button
              onClick={toggleLocale}
              class="absolute top-3 right-3 px-2 py-1 text-xs bg-gray-700 hover:bg-gray-600 rounded transition-colors"
              title="Switch language"
            >
              {state.locale === 'zh' ? 'EN' : '中文'}
            </button>
            <h1 class="text-2xl font-bold text-center mb-6">chatd</h1>
            <input
              type="text"
              placeholder={t('enterUsername')}
              value={inputUsername()}
              onInput={(e) => setInputUsername(e.currentTarget.value)}
              onKeyPress={handleKeyPress}
              class="w-full px-4 py-2 bg-gray-700 border border-gray-600 rounded-lg focus:outline-none focus:border-blue-500 mb-4"
            />
            <button
              onClick={joinChannel}
              disabled={!inputUsername().trim() || !wsConnected()}
              class="w-full py-2 bg-blue-600 hover:bg-blue-700 disabled:bg-gray-600 rounded-lg font-medium transition-colors"
            >
              {wsConnected() ? t('join') : t('connecting')}
            </button>
          </div>
        </div>
      </Show>

      <Show when={state.joined}>
        <div class="flex-1 flex overflow-hidden">
          <div class="w-56 bg-gray-800 border-r border-gray-700 p-4 flex flex-col">
            <h2 class="text-sm font-semibold text-gray-400 mb-2">{t('channels')}</h2>
            <div class="flex-1 overflow-y-auto">
              <For each={state.channels}>
                {(ch) => {
                  const isCurrent = () => ch === state.channel;
                  const isJoined = () => state.joinedChannels.includes(ch);
                  return (
                    <div
                      class={`px-3 py-2 rounded cursor-pointer mb-1 flex items-center justify-between ${
                        isCurrent()
                          ? 'bg-blue-600 text-white'
                          : isJoined()
                            ? 'bg-green-700 hover:bg-green-600'
                            : 'bg-gray-700 hover:bg-gray-600'
                      }`}
                      onClick={() => switchChannel(ch)}
                    >
                      <div class="flex items-center gap-1">
                        <span>@{ch}</span>
                        <Show when={isJoined()}>
                          <span class="text-xs opacity-60">{state.channelUsers[ch]?.length || 0}</span>
                        </Show>
                      </div>
                      <Show when={isJoined() && !isCurrent()}>
                        <span class="text-xs text-green-300">●</span>
                      </Show>
                    </div>
                  );
                }}
              </For>
            </div>
          </div>

          <div class="flex-1 flex flex-col">
            <div class="h-14 bg-gray-800 border-b border-gray-700 flex items-center justify-between px-4">
              <div class="flex items-center gap-2">
                <span class="text-lg font-medium">@{state.channel}</span>
                <span class="text-sm text-gray-400">({state.username})</span>
              </div>
              <div class="flex gap-2">
                <button
                  onClick={() => {
                    const users = state.channelUsers[state.channel] || [];
                    const text = t('onlineMembersPrefix') + (users.length ? users.join(', ') : t('none'));
                    setState('messages', state.channel, (msgs) => [...(msgs || []), { type: 'system', system: text }]);
                  }}
                  class="px-3 py-1 text-sm bg-gray-700 hover:bg-gray-600 rounded transition-colors"
                >
                  {t('members')}({state.channelUsers[state.channel]?.length || 0})
                </button>
                <Show when={state.channel !== 'channel'}>
                  <button
                    onClick={() => exitChannel(state.channel)}
                    class="px-3 py-1 text-sm bg-red-700 hover:bg-red-600 rounded transition-colors"
                  >
                    {t('exitChannel')}
                  </button>
                </Show>
                <button
                  onClick={downloadHistory}
                  class="px-3 py-1 text-sm bg-gray-700 hover:bg-gray-600 rounded transition-colors"
                >
                  {t('downloadHistory')}
                </button>
                <button
                  onClick={toggleLocale}
                  class="px-2 py-1 text-xs bg-gray-700 hover:bg-gray-600 rounded transition-colors"
                  title="Switch language"
                >
                  {state.locale === 'zh' ? 'EN' : '中文'}
                </button>
              </div>
            </div>

            <div class="flex-1 overflow-y-auto p-4 space-y-1.5">
              <For each={items()}>
                {(item) => (
                  <>
                    <Show when={item.kind === 'system'}>
                      <div class="message-enter text-gray-400 text-center text-sm py-1">
                        <span>{item.msg.system}</span>
                      </div>
                    </Show>
                    <Show when={item.kind === 'group'}>
                      <div class="message-enter">
                        <div class="flex gap-2 items-baseline">
                          <span class="font-medium text-blue-400">{item.group.username}</span>
                          <span class="text-xs text-gray-500">{new Date(item.group.timestamp).toLocaleString(state.locale === 'zh' ? 'zh-CN' : 'en-US')}</span>
                        </div>
                        <div class="ml-0">
                          <For each={item.group.messages}>
                            {(m) => (
                              <div class="text-gray-200">{m.content}</div>
                            )}
                          </For>
                        </div>
                      </div>
                    </Show>
                  </>
                )}
              </For>
              <div ref={messagesEndRef} />
            </div>

            <div class="p-4 bg-gray-800 border-t border-gray-700">
              <div class="flex gap-2">
                <textarea
                  ref={textareaRef}
                  placeholder={t('inputMessage')}
                  value={inputMessage()}
                  onInput={(e) => { setInputMessage(e.currentTarget.value); autoResize(e.currentTarget); }}
                  onKeyPress={handleKeyPress}
                  rows="1"
                  class="flex-1 px-4 py-2 bg-gray-700 border border-gray-600 rounded-lg focus:outline-none focus:border-blue-500 resize-none"
                />
                <button
                  onClick={sendMessage}
                  disabled={!inputMessage().trim()}
                  class="px-6 py-2 bg-blue-600 hover:bg-blue-700 disabled:bg-gray-600 rounded-lg font-medium transition-colors"
                >
                  {t('send')}
                </button>
              </div>
            </div>
          </div>
        </div>
      </Show>
    </div>
  );
};

export default App;
