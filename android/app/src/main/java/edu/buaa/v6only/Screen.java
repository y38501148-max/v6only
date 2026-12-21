package edu.buaa.v6only;

import android.app.Activity;
import android.view.View;
import android.widget.*;

/** Shared native controls, responsive content width and system-bar insets. */
final class Screen {
    static int dp(Activity a, int n) { return Math.round(n*a.getResources().getDisplayMetrics().density); }
    static LinearLayout page(Activity a, String title) {
        ScrollView scroll = new ScrollView(a);
        scroll.setBackgroundColor(a.getColor(R.color.page));
        scroll.setFillViewport(true);
        LinearLayout content = new LinearLayout(a);
        content.setOrientation(LinearLayout.VERTICAL);
        int p=dp(a,20); content.setPadding(p,p,p,dp(a,28));
        ScrollView.LayoutParams layout = new ScrollView.LayoutParams(-1,-2);
        layout.gravity=android.view.Gravity.CENTER_HORIZONTAL;
        scroll.addView(content,layout);
        a.setContentView(scroll);
        scroll.setOnApplyWindowInsetsListener((v,insets)->{
            android.graphics.Insets bars=insets.getSystemWindowInsets();
            v.setPadding(bars.left,bars.top,bars.right,bars.bottom); return insets;
        });
        scroll.addOnLayoutChangeListener((v,l,t,r,b,ol,ot,or,ob)->{
            int w=Math.min(r-l,dp(a,600));
            if(w>0 && content.getLayoutParams().width!=w) { content.getLayoutParams().width=w; content.requestLayout(); }
        });
        Button back=button(a,content,"返回"); back.setOnClickListener(v->a.finish());
        TextView heading=text(a,content,title,26); heading.setAccessibilityHeading(true);
        return content;
    }
    static TextView text(Activity a, LinearLayout parent, String value, int size) {
        TextView t=new TextView(a); t.setText(value); t.setTextSize(size);
        t.setTextColor(a.getColor(R.color.ink));
        t.setPadding(0,dp(a,8),0,dp(a,8));
        parent.addView(t,new LinearLayout.LayoutParams(-1,-2)); return t;
    }
    static LinearLayout card(Activity a,LinearLayout parent,String title) {
        LinearLayout group=new LinearLayout(a);
        group.setOrientation(LinearLayout.VERTICAL);
        group.setBackgroundResource(R.drawable.bg_card);
        int pad=dp(a,18);group.setPadding(pad,dp(a,10),pad,pad);
        LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(-1,-2);lp.topMargin=dp(a,14);
        parent.addView(group,lp);
        TextView heading=text(a,group,title,17);
        heading.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);heading.setAccessibilityHeading(true);
        return group;
    }
    static void note(Activity a,LinearLayout parent,String value) {
        TextView label=text(a,parent,value,13);label.setTextColor(a.getColor(R.color.muted));
        label.setLineSpacing(dp(a,3),1);
    }
    static String reason(String key) {
        return switch(key){
            case "no_aaaa" -> "未查到 IPv6 地址";
            case "chatgpt_ipv4" -> "ChatGPT 直连";
            case "literal_ipv4" -> "裸地址或未识别域名";
            case "mapping_expired" -> "域名映射过期";
            case "shared_ip" -> "多个域名共用地址";
            case "dns_unknown" -> "IPv6 解析异常";
            case "dns_partial" -> "部分 DNS 查询失败";
            case "dns_conflict" -> "CDN 别名不一致";
            case "ipv6_failed_fallback" -> "IPv6 失败后回退";
            case "rule_ipv4" -> "自定义 IPv4 直连";
            case "dns" -> "DNS 查询";
            case "ipv6_required","ipv6_response" -> "IPv6 直连";
            default -> "历史或未分类";
        };
    }
    static Button button(Activity a, LinearLayout parent, String value) {
        Button b=new Button(a); b.setText(value); b.setAllCaps(false); b.setMinHeight(dp(a,48));
        b.setBackgroundResource(R.drawable.bg_soft);
        b.setTextColor(a.getColor(R.color.accent));
        b.setStateListAnimator(null);
        android.util.TypedValue feedback=new android.util.TypedValue();
        if(a.getTheme().resolveAttribute(android.R.attr.selectableItemBackground,feedback,true)) b.setForeground(a.getDrawable(feedback.resourceId));
        LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(-1,-2);
        lp.topMargin=dp(a,8);parent.addView(b,lp); return b;
    }
}
