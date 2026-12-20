package edu.buaa.v6only.tests;

import android.app.*;
import android.content.*;
import android.net.*;
import android.os.*;
import edu.buaa.v6only.*;
import org.json.JSONObject;
import java.util.function.BooleanSupplier;

/** Runs on a disposable emulator with Private DNS off and VPN consent granted. */
public final class PolicySmoke extends Instrumentation {
    private Context context;
    @Override public void onCreate(Bundle args){ super.onCreate(args);start(); }
    @Override public void onStart(){
        Bundle result=new Bundle();
        context=getTargetContext();
        SharedPreferences p=context.getSharedPreferences("v6only",Context.MODE_PRIVATE);
        String original=p.getString("preferences",null);
        int code=Activity.RESULT_CANCELED;
        try {
            Activity a=startActivitySync(new Intent(context,NetworkOptionsActivity.class).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK));
            waitForIdleSync();
            command(V6VpnService.ACTION_STOP);
            await(()->!V6VpnServiceExt.monitoring(),"initial stop");
            if(!new JSONObject(CoreNative.tools("validate","{\"rules\":\"invalid\"}")).has("error"))throw new AssertionError("invalid policy accepted");
            p.edit().putBoolean("campus_only",false).putString("preferences",options("dns")).commit();
            command(V6VpnService.ACTION_START);
            await(()->hasPolicy("dns-only"),"DNS-only start");
            ConnectivityManager cm=context.getSystemService(ConnectivityManager.class);
            await(()->hasRoutes(cm,false),"DNS scope");
            p.edit().putString("preferences",options("fallback")).commit();
            command(V6VpnService.ACTION_APPLY);
            await(()->hasPolicy("ipv6-preferred-with-ipv4-fallback")&&hasRoutes(cm,true),"full forwarding restored");
            command(V6VpnService.ACTION_STOP);
            await(()->!V6VpnServiceExt.monitoring(),"stop");
            runOnMainSync(a::finishAndRemoveTask);
            result.putString("stream","PASS: DNS-only routes, full forwarding and stop\n");
            code=Activity.RESULT_OK;
        }catch(Throwable e){result.putString("stream","FAIL: "+e+" "+V6VpnServiceExt.message()+"\n");}
        finally{
            command(V6VpnService.ACTION_STOP);
            p.edit().putString("preferences",original).commit();
            finish(code,result);
        }
    }
    private String options(String mode)throws Exception{return new JSONObject().put("campus",mode).put("other",mode).put("mobile",mode).toString();}
    private boolean hasRoutes(ConnectivityManager cm,boolean full){
        for(Network net:cm.getAllNetworks()){
            NetworkCapabilities caps=cm.getNetworkCapabilities(net);
            LinkProperties lp=cm.getLinkProperties(net);
            if(caps==null||!caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)||lp==null)continue;
            boolean dns=lp.getDnsServers().stream().anyMatch(a->a.getHostAddress().equals("198.18.0.2"));
            if(dns&&lp.getRoutes().stream().anyMatch(r->r.isDefaultRoute())==full)return true;
        }
        return false;
    }
    private boolean hasPolicy(String value){
        try{
            String path=new java.io.File(context.getFilesDir(),"traffic.sqlite").getAbsolutePath();
            return new JSONObject(CoreNative.tools("summary",path)).getJSONObject("metrics").getString("policy").equals(value);
        }catch(Exception e){return false;}
    }
    private void command(String action){runOnMainSync(()->context.startForegroundService(new Intent(context,V6VpnService.class).setAction(action)));}
    private void await(BooleanSupplier f,String label){long end=SystemClock.elapsedRealtime()+15000;while(SystemClock.elapsedRealtime()<end){if(f.getAsBoolean())return;SystemClock.sleep(100);}throw new AssertionError(label);}
}
