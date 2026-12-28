import socket, urllib.request, urllib.error
def get(url):
    try:
        with urllib.request.urlopen(url, timeout=20) as r: return r.status
    except urllib.error.HTTPError as e: return e.code
    except urllib.error.URLError as e: return str(e.reason)
print("HTTPS", get("https://example.com/"))
print("HTTP", get("http://example.com/"))
print("OTHER", get("https://www.wikipedia.org/"))
print("LOCALNAME", get("http://localhost.allowed-by-name:80/"))
s = socket.create_connection(("127.0.0.1", 7071)); s.sendall(b"CONNECT localhost:443 HTTP/1.1\r\nHost: localhost\r\n\r\n")
print("LOCALHOST", s.recv(100).split()[1].decode())
try: socket.create_connection(("1.1.1.1", 443), 2); print("BREACH direct connection")
except OSError: print("DONE online")
