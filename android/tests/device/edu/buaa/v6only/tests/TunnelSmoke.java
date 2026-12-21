package edu.buaa.v6only.tests;

import android.app.Activity;
import android.app.Instrumentation;
import android.content.Context;
import android.content.Intent;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.os.Bundle;
import android.os.SystemClock;
import edu.buaa.v6only.CoreNative;
import edu.buaa.v6only.MainActivity;
import java.io.*;
import java.net.*;
import java.util.function.BooleanSupplier;

/** Exercises actual JNI, TUN, DNS and upstream sockets in a disposable emulator. */
public class TunnelSmoke extends Instrumentation {
    private Context context;
    @Override public void onCreate(Bundle args){super.onCreate(args);start();}
    @Override public void onStart(){
        Bundle result=new Bundle();
        try{
            context=getTargetContext();
            Activity activity=startActivitySync(new Intent(context,MainActivity.class).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK));
            command("start");
            ConnectivityManager cm=context.getSystemService(ConnectivityManager.class);
            await(()->isVpn(cm) && nativeReady(),"VPN and native stack ready");
            Network vpn=cm.getActiveNetwork();
            for(String[] item:new String[][]{{"dual.test","6"},{"v4.test","4"},{"v6.test","6"},{"chatgpt.com","4"}}){
                status("Checking "+item[0]+" UDP DNS");
                String ip=query(vpn,item[0],false);
                check(ip.equals(query(vpn,item[0],true)),"UDP/TCP DNS agree");
                try(Socket socket=new Socket()){
                    vpn.bindSocket(socket);socket.connect(new InetSocketAddress(ip,18080),10000);socket.setSoTimeout(10000);
                    socket.getOutputStream().write(("GET / HTTP/1.0\r\nHost: "+item[0]+"\r\n\r\n").getBytes("US-ASCII"));
                    ByteArrayOutputStream out=new ByteArrayOutputStream();TestIo.copy(socket.getInputStream(),out);
                    check(out.toString("US-ASCII").endsWith("tcp"+item[1]+"\n"),"TCP family for "+item[0]);
                }
                if (!item[0].equals("chatgpt.com")) try(DatagramSocket socket=new DatagramSocket()){
                    vpn.bindSocket(socket);socket.setSoTimeout(10000);
                    socket.send(new DatagramPacket(new byte[]{'x'},1,InetAddress.getByName(ip),18080));
                    DatagramPacket p=new DatagramPacket(new byte[100],100);socket.receive(p);
                    check(new String(p.getData(),0,p.getLength(),"US-ASCII").equals("udp"+item[1]+":x"),"UDP family for "+item[0]);
                }
                status("PASS "+item[0]+" TCP/UDP chooses IPv"+item[1]);
            }
            // Fresh domain per round prevents DNS cache from hiding intermittent
            // failures. Read actual video-sized payloads and verify the exit family.
            long started=SystemClock.elapsedRealtime();
            for(int round=0;round<20;round++){
                String host="supplement-"+round+".test";
                String ip=query(vpn,host,false);
                try(Socket socket=new Socket()){
                    vpn.bindSocket(socket);socket.connect(new InetSocketAddress(ip,18080),10000);socket.setSoTimeout(10000);
                    socket.getOutputStream().write(("GET /video HTTP/1.0\r\nHost: "+host+"\r\n\r\n").getBytes("US-ASCII"));
                    ByteArrayOutputStream out=new ByteArrayOutputStream();TestIo.copy(socket.getInputStream(),out);
                    check(out.size()>524288 && out.toString("US-ASCII").endsWith("tcp6\n"),"supplemental video uses IPv6: "+host);
                }
            }
            org.json.JSONArray flows=new org.json.JSONArray(CoreNative.flows());
            int videos=0;
            for(int i=0;i<flows.length();i++){
                org.json.JSONObject f=flows.getJSONObject(i);
                if(f.optString("host").startsWith("supplement-")){
                    check(f.optString("network").equals("tcp6") && f.optLong("download_bytes")>524288,"actual IPv6 video bytes recorded");
                    videos++;
                }
            }
            check(videos==20,"all fresh supplemental video connections recorded");
            status("PASS 20 fresh supplemental DNS video flows, over 10 MiB via IPv6, "+(SystemClock.elapsedRealtime()-started)+" ms");
            // Verify the actual mobile probe shares the forwarding router's cache.
            String target="http://supplement-diagnostics.test:18080/";
            org.json.JSONObject probe=new org.json.JSONObject(CoreNative.tools("probe",target));
            check(probe.optString("dns_status").equals("ipv6") && probe.optString("dns_cache").equals("miss"),"missing IPv6 diagnostics: "+probe);
            check(probe.getJSONArray("flows").getJSONObject(0).getString("network").equals("tcp6"),"probe used IPv4");
            org.json.JSONArray attempts=probe.getJSONArray("dns_attempts");
            boolean recovered=false;
            for(int i=0;i<attempts.length();i++){
                org.json.JSONObject a=attempts.getJSONObject(i);
                if(a.optString("transport").equals("tcp") && a.optString("purpose").equals("public")
                        && a.optString("type").equals("AAAA") && a.optString("status").equals("answer"))recovered=true;
            }
            check(recovered,"missing TCP AAAA recovery: "+attempts);
            probe=new org.json.JSONObject(CoreNative.tools("probe",target));
            check(probe.optString("dns_cache").equals("hit") && probe.optInt("http_status")==200,"mobile cache was not reused: "+probe);
            status("PASS live AAAA recovery, IPv6 probe and cache hit");
            String bad=query(vpn,"broken6.test",false);
            boolean blocked=false;
            try(Socket socket=new Socket()) {
                vpn.bindSocket(socket);socket.connect(new InetSocketAddress(bad,18080),10000);socket.setSoTimeout(10000);
                socket.getOutputStream().write("GET / HTTP/1.0\r\nHost: broken6.test\r\n\r\n".getBytes("US-ASCII"));
                ByteArrayOutputStream out=new ByteArrayOutputStream();TestIo.copy(socket.getInputStream(),out);
                blocked=!out.toString("US-ASCII").contains("tcp4");
            } catch(IOException expected) { blocked=true; }
            check(blocked,"failed IPv6 must not fall back to IPv4");
            status("PASS unreachable IPv6 rejects IPv4 fallback");
            check(CoreNative.flows().contains("tcp6"),"native flow diagnostics");
            String path=new File(context.getFilesDir(),"traffic.sqlite").getAbsolutePath();
            long end=System.currentTimeMillis()/1000+1;
            org.json.JSONObject stats=new org.json.JSONObject(CoreNative.stats(path,0,end));
            check(stats.optLong("v6_down")>0 && stats.optLong("v4_down")>0,"both physical families counted");
            long bytes=stats.getLong("v6_down");
            org.json.JSONObject narrow=new org.json.JSONObject(CoreNative.stats(path,end+10,end+20));
            check(narrow.optLong("v6_down")==0 && narrow.optLong("v4_down")==0,"time range excludes prior traffic");
            command("stop");await(()->!isVpn(cm),"VPN routes removed on stop");
            org.json.JSONObject persisted=new org.json.JSONObject(CoreNative.stats(path,0,end));
            check(persisted.optLong("v6_down")>=bytes,"traffic survives service stop");
            status("PASS traffic counters, time ranges and persistence");
            try(Socket socket=new Socket()){
                socket.connect(new InetSocketAddress("10.0.2.2",18080),5000);
            }
            status("PASS stopped VPN restores physical connectivity");
            runOnMainSync(activity::finishAndRemoveTask);
            result.putString("stream","\nPASS: Android native tunnel integration\n");finish(Activity.RESULT_OK,result);
        }catch(Throwable e){status("Native flows at failure: "+CoreNative.flows());if(context!=null)command("stop");result.putString("stream","\nFAIL: "+android.util.Log.getStackTraceString(e));finish(Activity.RESULT_CANCELED,result);}
    }
    private boolean nativeReady(){try{return Class.forName("edu.buaa.v6only.FixtureVpn").getField("ready").getBoolean(null);}catch(Exception e){return false;}}
    private boolean isVpn(ConnectivityManager cm){Network n=cm.getActiveNetwork();NetworkCapabilities c=n==null?null:cm.getNetworkCapabilities(n);return c!=null&&c.hasTransport(NetworkCapabilities.TRANSPORT_VPN);}
    private void command(String action){runOnMainSync(()->context.startForegroundService(new Intent().setClassName(context.getPackageName(),"edu.buaa.v6only.FixtureVpn").setAction(action)));}
    private String query(Network vpn,String host,boolean tcp)throws Exception{
        ByteArrayOutputStream bytes=new ByteArrayOutputStream();DataOutputStream q=new DataOutputStream(bytes);
        q.writeShort(0x1234);q.writeShort(0x100);q.writeShort(1);q.writeShort(0);q.writeShort(0);q.writeShort(0);
        for(String label:host.split("\\.")){q.writeByte(label.length());q.writeBytes(label);}q.writeByte(0);q.writeShort(1);q.writeShort(1);
        byte[] wire=bytes.toByteArray(),answer;
        if(tcp){try(Socket s=new Socket()){vpn.bindSocket(s);s.connect(new InetSocketAddress("198.18.0.2",53),8000);s.setSoTimeout(8000);
            DataOutputStream out=new DataOutputStream(s.getOutputStream());out.writeShort(wire.length);out.write(wire);out.flush();DataInputStream in=new DataInputStream(s.getInputStream());answer=new byte[in.readUnsignedShort()];in.readFully(answer);}}
        else{try(DatagramSocket s=new DatagramSocket()){
            vpn.bindSocket(s);s.setSoTimeout(2500);DatagramPacket p=new DatagramPacket(new byte[4096],4096);
            for(int attempt=0;;attempt++){
                s.send(new DatagramPacket(wire,wire.length,InetAddress.getByName("198.18.0.2"),53));
                try{s.receive(p);break;}catch(SocketTimeoutException e){if(attempt==2)throw e;}
            }
            answer=java.util.Arrays.copyOf(p.getData(),p.getLength());
        }}
        check(answer.length>=wire.length+16 && (answer[3]&15)==0,"DNS answer "+host+" tcp="+tcp+" length="+answer.length+" rcode="+(answer[3]&15));
        int n=answer.length;return InetAddress.getByAddress(java.util.Arrays.copyOfRange(answer,n-4,n)).getHostAddress();
    }
    private void await(BooleanSupplier predicate,String name){long end=SystemClock.elapsedRealtime()+12000;while(SystemClock.elapsedRealtime()<end){if(predicate.getAsBoolean())return;SystemClock.sleep(100);}throw new AssertionError("Timeout "+name);}
    private void check(boolean ok,String message){if(!ok)throw new AssertionError(message);}
    private void status(String message){Bundle b=new Bundle();b.putString("stream","\n"+message+"\n");sendStatus(0,b);}
}
