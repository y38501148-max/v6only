package edu.buaa.v6only;

import android.app.Activity;
import android.content.*;
import android.os.Bundle;
import android.text.InputType;
import android.widget.*;
import org.json.JSONObject;
import org.json.JSONArray;
import android.view.View;
import java.util.*;
import java.util.concurrent.*;

public class NetworkOptionsActivity extends Activity {
    private final ExecutorService worker=Executors.newSingleThreadExecutor();
    private final String[] modes={"","strict","fallback","dns"};
    private final String[] races={"auto","always","off"};
    private SharedPreferences prefs;
    private JSONObject saved;
    private Spinner campus,other,mobile,racing;
    private CheckBox doh,hot;
    private EditText rules,budget;
    private TextView feedback;

    private Spinner select(LinearLayout group,String label,String key,String[] keys,String... choices){
        Screen.text(this,group,label,15);
        Spinner field=new Spinner(this);
        field.setAdapter(new ArrayAdapter<>(this,android.R.layout.simple_spinner_dropdown_item,choices));
        field.setSelection(Math.max(0,Arrays.asList(keys).indexOf(saved.optString(key))));
        field.setMinimumHeight(Screen.dp(this,48));
        group.addView(field,new LinearLayout.LayoutParams(-1,-2));
        return field;
    }
    private Spinner profile(LinearLayout group,String label,String key){
        return select(group,label,key,modes,"跟随首页开关","严格 IPv6","允许 IPv4 回退","DNS 轻量模式（实验）");
    }
    private CheckBox check(LinearLayout group,String title,String key){
        CheckBox c=new CheckBox(this);
        c.setText(title);c.setChecked(saved.optBoolean(key));c.setMinHeight(Screen.dp(this,48));
        group.addView(c);return c;
    }
    private EditText field(LinearLayout group,String label,String hint){
        Screen.text(this,group,label,15);
        EditText input=new EditText(this);
        input.setHint(hint);input.setTextSize(15);input.setMinHeight(Screen.dp(this,48));
        input.setContentDescription(label);
        group.addView(input,new LinearLayout.LayoutParams(-1,-2));return input;
    }
    @Override protected void onCreate(Bundle state){
        super.onCreate(state);
        prefs=getSharedPreferences("v6only",MODE_PRIVATE);
        try{saved=new JSONObject(state==null?prefs.getString("preferences","{}"):state.getString("draft","{}"));}
        catch(Exception e){saved=new JSONObject();}
        LinearLayout page=Screen.page(this,"网络策略");
        LinearLayout group=Screen.card(this,page,"自动切换");
        campus=profile(group,"校园网","campus");
        other=profile(group,"其他 Wi-Fi 和有线网络","other");
        mobile=profile(group,"移动数据","mobile");
        Screen.note(this,group,"轻量模式仍占用 VPN，仅处理 DNS。系统选择协议，业务流量不计入统计。始终开启 VPN、锁定或私人 DNS 生效时改用严格转发。");
        group=Screen.card(this,page,"解析与连接");
        racing=select(group,"IPv6 多端口竞速","racing",races,"自适应","始终竞速","关闭");
        doh=check(group,"使用 DoH 补查公网 IPv6","doh");
        Screen.note(this,group,"网络 DNS 优先。开启后，公网补查全程使用阿里和腾讯 DoH。关闭时，遇到未返回 IPv6 的 CDN 别名仍会用 DoH 核对。调度补查使用预设网段，不传设备网段。");
        hot=check(group,"在线更新连接参数","hot");
        Screen.note(this,group,"从 GitHub 获取签名的竞速间隔、备用节点和 DNS 查询等待时间。仅影响新连接。");
        group=Screen.card(this,page,"域名分流");
        rules=field(group,"每行一个域名和策略","example.org strict");
        rules.setMinLines(3);rules.setText(saved.optString("rules"));
        rules.setInputType(InputType.TYPE_CLASS_TEXT|InputType.TYPE_TEXT_FLAG_MULTI_LINE|InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS);
        Screen.note(this,group,"strict 有 IPv6 时强制使用，ipv6 无 IPv6 时阻止连接，fallback 允许回退，ipv4 强制 IPv4。匹配子域名，优先使用最具体的规则。仅完整转发生效。");
        group=Screen.card(this,page,"IPv4 月度预算");
        budget=field(group,"预算（MiB）","0 表示关闭");
        budget.setInputType(InputType.TYPE_CLASS_NUMBER);
        if(saved.optLong("budget_mib")>0)budget.setText(saved.optString("budget_mib"));
        Screen.note(this,group,"按本地自然月计算，达到 80% 或用完时在首页提醒。统计仅覆盖核心转发的流量。");
        feedback=Screen.text(this,page,"允许回退、IPv4 直连和轻量模式可能产生 IPv4 费用。更改连接策略会重连。",14);
        feedback.setAccessibilityLiveRegion(android.view.View.ACCESSIBILITY_LIVE_REGION_POLITE);
        Screen.button(this,page,"保存策略").setOnClickListener(v->save());
        group=Screen.card(this,page,"站点检测");
        EditText url=field(group,"HTTPS 站点","www.bilibili.com");
        url.setSingleLine(true);url.setInputType(InputType.TYPE_TEXT_VARIATION_URI);
        Button probe=Screen.button(this,group,"检测连接");
        TextView result=Screen.text(this,group,"检测使用当前运行中的核心策略。",14);
        Button showDetails=Screen.button(this,group,"查看 DNS 查询详情");
        TextView details=Screen.text(this,group,"",13);
        details.setTextIsSelectable(true);
        showDetails.setVisibility(View.GONE);
        details.setVisibility(View.GONE);
        showDetails.setOnClickListener(v->{
            boolean open=details.getVisibility()!=View.VISIBLE;
            details.setVisibility(open?View.VISIBLE:View.GONE);
            showDetails.setText(open?"收起 DNS 查询详情":"查看 DNS 查询详情");
        });
        probe.setOnClickListener(v->{
            String address=url.getText().toString().trim();
            if(address.isEmpty())address="www.bilibili.com";
            final String target=address;
            probe.setEnabled(false);result.setText("正在检测…");
            showDetails.setVisibility(View.GONE);
            details.setVisibility(View.GONE);
            worker.execute(()->{
                String report,trace="";
                try{
                    JSONObject response=new JSONObject(CoreNative.tools("probe",target));
                    StringBuilder b=new StringBuilder();
                    if(!response.optString("error").isEmpty())b.append("检测失败\n");
                    else b.append("HTTP ").append(response.optInt("http_status")).append("\n");
                    appendDnsSummary(b,response);
                    trace=dnsTrace(response.optJSONArray("dns_attempts"));
                    for(String key:new String[]{"dns","connect","tls","http","duration"}){
                        if(response.has(key+"_ms"))b.append(key.toUpperCase(Locale.ROOT)).append("  ").append(response.optLong(key+"_ms")).append(" ms\n");
                    }
                    report=b.append(response.optString("error")).toString().trim();
                }catch(Exception ex){report="暂时无法检测";}
                final String text=report,traceText=trace;
                runOnUiThread(()->{
                    if(isDestroyed())return;
                    result.setText(text);
                    details.setText(traceText);
                    showDetails.setText("查看 DNS 查询详情");
                    showDetails.setVisibility(traceText.isEmpty()?View.GONE:View.VISIBLE);
                    probe.setEnabled(true);
                });
            });
        });
    }
    private static void appendDnsSummary(StringBuilder b,JSONObject response){
        String status=switch(response.optString("dns_status")){
            case "ipv6" -> "已查到 IPv6 地址";
            case "no_aaaa" -> "本轮未查到 AAAA";
            case "dns_partial" -> "本轮未查到 AAAA，部分查询失败";
            case "dns_conflict" -> "CDN 别名不一致，本轮未查到 AAAA";
            case "dns_failed" -> "DNS 查询失败";
            case "ipv4_policy" -> "按策略使用 IPv4";
            case "literal" -> "直接使用 IP 地址";
            default -> "";
        };
        if(!status.isEmpty()){
            b.append(status).append(switch(response.optString("dns_cache")){
                case "hit" -> " · 命中缓存";
                case "shared" -> " · 复用并发查询";
                case "miss" -> " · 新查询";
                default -> "";
            }).append('\n');
        }
        JSONArray flows=response.optJSONArray("flows");
        if(flows!=null && flows.length()>0){
            JSONObject flow=flows.optJSONObject(0);
            if(flow!=null){
                b.append(flow.optString("network")).append(" → ").append(flow.optString("remote")).append('\n');
                if(flow.optString("reason").equals("ipv6_failed_fallback"))b.append("IPv6 连接失败，已回退 IPv4\n");
            }
        }
    }
    private static String dnsTrace(JSONArray attempts) throws Exception {
        if(attempts==null)return "";
        StringBuilder b=new StringBuilder();
        for(int i=0;i<attempts.length();i++){
            JSONObject a=attempts.getJSONObject(i);
            String label=switch(a.optString("status")){
                case "answer" -> "有记录";
                case "cname" -> "仅别名";
                case "nodata" -> "无记录";
                case "nxdomain" -> "域名不存在";
                case "timeout" -> "超时";
                case "canceled" -> "已取消";
                default -> "失败";
            };
            if(a.optString("purpose").equals("recheck"))b.append("新连接复查 · ");
            b.append(a.optString("transport").toUpperCase(Locale.ROOT)).append(' ');
            if(a.has("provider"))b.append(a.optString("provider")).append(' ');
            b.append(a.optString("source")).append(" · ").append(a.optString("type")).append(" · ").append(label);
            if(a.optLong("ms",-1)>=0)b.append(" · ").append(a.optLong("ms")).append(" ms");
            if(a.has("view"))b.append("\nECS ").append(a.optString("view"));
            b.append('\n').append(a.optString("name"));
            for(String field:new String[]{"cnames","aaaa"}){
                JSONArray values=a.optJSONArray(field);
                if(values!=null)for(int j=0;j<values.length();j++){
                    b.append(field.equals("cnames")?" → ":"\n").append(values.optString(j));
                }
            }
            b.append("\n\n");
        }
        return b.toString().trim();
    }
    private JSONObject draft() throws Exception {
        String value=budget.getText().toString().trim();
        return new JSONObject().put("campus",modes[campus.getSelectedItemPosition()]).put("mobile",modes[mobile.getSelectedItemPosition()])
                .put("other",modes[other.getSelectedItemPosition()]).put("racing",races[racing.getSelectedItemPosition()]).put("doh",doh.isChecked())
                .put("hot",hot.isChecked()).put("rules",rules.getText().toString().trim()).put("budget_mib",value.isEmpty()?0:Long.parseLong(value));
    }
    @Override protected void onSaveInstanceState(Bundle out){
        try{out.putString("draft",draft().toString());}catch(Exception ignored){}
        super.onSaveInstanceState(out);
    }
    private void save(){
        try{
            String json=draft().toString();
            String error=new JSONObject(CoreNative.tools("validate",json)).optString("error");
            if(!error.isEmpty()){feedback.setText(error);return;}
            if(!prefs.edit().putString("preferences",json).commit()){feedback.setText("无法保存设置");return;}
            finish();
        }catch(Exception e){feedback.setText("请检查流量预算和域名规则");}
    }
    @Override protected void onDestroy(){worker.shutdownNow();super.onDestroy();}
}
