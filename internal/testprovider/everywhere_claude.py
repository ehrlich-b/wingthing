import datetime, json, os, subprocess, sys, tty, uuid

args = sys.argv[1:]
if args == ['--version']:
    print('fake-claude 1.0')
    sys.exit(0)
with open(args[args.index('--settings') + 1]) as f:
    hooks = json.load(f)['hooks']
provider = args[args.index('--session-id') + 1]
project = os.getcwd().replace('/', '-')
transcript = os.path.join(os.environ['HOME'], '.claude', 'projects', project, provider + '.jsonl')
os.makedirs(os.path.dirname(transcript), exist_ok=True)

def record(role, text):
    value = {'uuid': str(uuid.uuid4()), 'type': role, 'sessionId': provider,
             'timestamp': datetime.datetime.now(datetime.timezone.utc).isoformat(),
             'message': {'role': role, 'content': text}}
    with open(transcript, 'a') as f:
        f.write(json.dumps(value) + '\n')

def hook(kind, **extra):
    payload = {'hook_event_name': kind, 'session_id': provider}
    payload.update(extra)
    for entry in hooks.get(kind, []):
        for command in entry['hooks']:
            subprocess.run(['/bin/sh', '-c', command['command']],
                           input=json.dumps(payload).encode(), check=True)

tty.setraw(0)
hook('SessionStart', source='startup')
record('assistant', 'Earlier investigation: transcript-needle-orchid identifies the old DNS decision.')
record('assistant', 'Ready for the next check.')
hook('Notification', notification_type='idle_prompt')
os.write(1, b'Everywhere fixture ready\r\n> ')
# The test watches this event after installing a filesystem watch.
with open('.everywhere-ready', 'w') as f:
    f.write('ready\n')
buffer = b''
while True:
    chunk = os.read(0, 1)
    if not chunk:
        break
    if chunk == b'\x03':
        buffer = b''
        continue
    if chunk != b'\r':
        buffer += chunk
        continue
    text = buffer.decode().removeprefix('\x1b[200~').removesuffix('\x1b[201~')
    buffer = b''
    record('user', text)
    hook('UserPromptSubmit', prompt=text)
    reply = 'Everywhere reply: ' + text
    record('assistant', reply)
    os.write(1, reply.encode() + b'\r\n> ')
    hook('Stop')
    if text == 'Request human approval':
        hook('Notification', notification_type='permission_prompt')
