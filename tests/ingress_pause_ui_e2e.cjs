// Run against a built panel with synthetic administrator API responses.
const {chromium}=require('playwright');
const assert=require('node:assert/strict');
const http=require('node:http'),fs=require('node:fs'),path=require('node:path');
const root=path.resolve(__dirname,'../web/dist');
const server=http.createServer((req,res)=>{
 const name=new URL(req.url,'http://localhost').pathname;
 const file=path.resolve(root,name==='/admin/node_groups'?'pages/admin_node_groups.html':'.'+name);
 if(!file.startsWith(root+path.sep)||!fs.existsSync(file)){res.writeHead(404);res.end();return}
 res.setHeader('Content-Type',({'.html':'text/html; charset=utf-8','.js':'text/javascript','.css':'text/css','.svg':'image/svg+xml'})[path.extname(file)]||'application/octet-stream');
 fs.createReadStream(file).pipe(res);
});
(async()=>{
 await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
 const browser=await chromium.launch({headless:true,...(process.env.NEKOPASS_BROWSER?{executablePath:process.env.NEKOPASS_BROWSER}:{})});
 try{
  const page=await browser.newPage({viewport:{width:1760,height:1000}});
  page.setDefaultTimeout(8000);
  const errors=[],writes=[];
  page.on('pageerror',e=>errors.push(e.message));
  await page.addInitScript(()=>localStorage.setItem('nekopass-theme-v3','light'));
  const nodes=[1,2,3].map(id=>({id,name:'香港 0'+id,group_ids:[12],ingress_enabled:true}));
  let group={id:12,name:'香港03集',group_type:'ingress',connection_address:'hk.example.test',enabled:true,node_ids:[1,2,3],plan_count:0,sort_order:0};
  let refreshes=0;
  await page.route('**/api/v1/**',async route=>{
   const req=route.request(),api=new URL(req.url()).pathname.slice('/api/v1/'.length);
   let data={name:'Nekopass'};
   if(api==='me')data={id:1,username:'admin',is_admin:true};
   if(api==='admin/nodes')data=nodes;
   if(api==='admin/node-groups')data=[group];
   if(api==='admin/node-groups/12'&&req.method()==='PUT'){
    writes.push(req.postDataJSON());group={...group,...writes.at(-1)};data={id:12};
   }
   if(api==='admin/node-groups/12/assist'){
    refreshes++;
    data={...group,members:nodes.map((n,i)=>({...n,enabled:true,online:true,group_enabled:true,phase:['observing','applying','recovering'][i],
     observed_seconds:[311,600,0][i],window_bytes:[2340000000,4518000000,0][i],bytes_per_second:[4125000,5500000,0][i],
     high_seconds:[194,420,0][i],remaining_seconds:i===1?12:0,last_trigger:i?Date.parse('2026-12-05T18:00:29+08:00')/1000:null}))};
   }
   return route.fulfill({json:data});
  });
  const url='http://127.0.0.1:'+server.address().port+'/admin/node_groups';
  const dialog=page.getByRole('dialog');
  const click=name=>page.getByRole('button',{name,exact:true}).click();
  const toggle=dialog.getByRole('switch',{name:'辅助暂停'});
  const assist=page.getByRole('link',{name:'辅助',exact:true});
  async function snapshot(name){
   if(!process.env.NEKOPASS_UI_SCREENSHOT_DIR)return;
   const dir=process.env.NEKOPASS_UI_SCREENSHOT_DIR;fs.mkdirSync(dir,{recursive:true});
   await page.screenshot({path:path.join(dir,name+'.png'),animations:'disabled'});
  }
  await page.goto(url);
  await click('创建节点组');
  await dialog.getByText('出口',{exact:true}).click();
  assert.equal(await toggle.count(),0);
  await dialog.getByText('入口',{exact:true}).click();
  assert.equal(await toggle.getAttribute('aria-checked'),'false');
  await click('取消');await dialog.waitFor({state:'hidden'});
  assert.equal(await assist.count(),0);
  await click('编辑');await toggle.press('Space');
  await dialog.getByText('带宽阈值（Mbps）',{exact:true}).waitFor();
  await dialog.getByText('达标时间可以不连续，不必等满窗口。',{exact:false}).waitFor();
  await dialog.getByText('启用节点组',{exact:true}).scrollIntoViewIfNeeded();
  await snapshot('assist-settings');
  await dialog.getByText('窗口流量超限',{exact:true}).click();
  assert.equal(await dialog.getByText('带宽阈值（Mbps）',{exact:true}).count(),0);
  const gb=dialog.getByText('流量阈值（GB）',{exact:true}).locator('..').locator('input');
  await gb.fill('0.125');await gb.blur();await click('保存节点组');await assist.waitFor();
  assert.equal(writes[0].assist_pause.traffic_gb,0.125);
  assert.equal(writes[0].assist_pause.mode,'traffic');
  await click('编辑');assert.equal(await gb.inputValue(),'0.125');
  await dialog.getByText('高带宽时间占比',{exact:true}).click();
  await click('保存节点组');await dialog.waitFor({state:'hidden'});
  assert.equal(writes[1].assist_pause.mode,'bandwidth');
  await assist.click();
  await page.getByText('观察中',{exact:true}).waitFor();
  await page.getByText('应用中',{exact:true}).waitFor();
  await page.getByText('恢复中',{exact:true}).waitFor();
  assert.match(await page.locator('tbody').innerText(),/70\.00%/);
  assert.match(await page.locator('tbody').innerText(),/2026-12-05 18:00:29/);
  await snapshot('assist-details');
  await page.waitForResponse(r=>r.url().endsWith('/12/assist'));
  assert.ok(refreshes>=2);
  await page.getByRole('link',{name:'返回节点组'}).click();
  await click('编辑');await toggle.press('Space');await click('保存节点组');
  await assist.waitFor({state:'hidden'});assert.equal(writes[2].assist_pause.enabled,false);
  assert.deepEqual(errors,[]);console.log('PASS ingress pause modes, settings, status polling and navigation');
 }finally{await browser.close();await new Promise(resolve=>server.close(resolve))}
})().catch(e=>{console.error(e);server.close();process.exitCode=1});
