# Minimal HTTP forward proxy for G-B scenario 3: logs requests, forwards absolute-URI.
import socket,threading,sys
log=open(sys.argv[2],'a',buffering=1)
def handle(c):
    try:
        data=b''
        while b'\r\n\r\n' not in data: 
            chunk=c.recv(65536)
            if not chunk: return
            data+=chunk
        head,rest=data.split(b'\r\n\r\n',1)
        line=head.split(b'\r\n')[0].decode('latin1')
        log.write(line+'\n')
        parts=line.split(' ')
        if len(parts)<2: return
        if parts[0]=='CONNECT':  # JFrog CLI tunnels even for http targets
            host,_,port=parts[1].rpartition(':')
            up=socket.create_connection((host,int(port or 80)),timeout=30)
            c.sendall(b'HTTP/1.1 200 Connection Established\r\n\r\n')
            if rest: up.sendall(rest)
            def pump2(a,b):
                try:
                    while True:
                        d=a.recv(262144)
                        if not d: break
                        b.sendall(d)
                except Exception: pass
                try: b.shutdown(socket.SHUT_WR)
                except Exception: pass
            threading.Thread(target=pump2,args=(c,up),daemon=True).start()
            pump2(up,c); return
        # Byte-preserving absolute-URI rewrite: request paths may carry raw
        # UTF-8 (Chinese layer names); decode/re-encode would corrupt them.
        raw=head.split(b'\r\n')[0].split(b' ')
        from urllib.parse import urlparse
        u=urlparse(raw[1].decode('latin1')); host=u.hostname; port=u.port or 80
        rest_path=raw[1].split(b'://',1)[1]
        slash=rest_path.find(b'/')
        path=rest_path[slash:] if slash>=0 else b'/'
        lines=head.split(b'\r\n'); lines[0]=raw[0]+b' '+path+b' HTTP/1.1'
        lines=[l for l in lines if not l.lower().startswith(b'proxy-')]
        up=socket.create_connection((host,port),timeout=30)
        up.sendall(b'\r\n'.join(lines)+b'\r\n\r\n'+rest)
        def pump(a,b):
            try:
                while True:
                    d=a.recv(262144)
                    if not d: break
                    b.sendall(d)
            except Exception: pass
            try: b.shutdown(socket.SHUT_WR)
            except Exception: pass
        threading.Thread(target=pump,args=(c,up),daemon=True).start()
        pump(up,c)
    except Exception as e:
        log.write(f'proxy-error {e}\n')
    finally:
        try: c.close()
        except Exception: pass
srv=socket.socket(); srv.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
srv.bind(('127.0.0.1',int(sys.argv[1]))); srv.listen(64)
while True:
    c,_=srv.accept(); threading.Thread(target=handle,args=(c,),daemon=True).start()
