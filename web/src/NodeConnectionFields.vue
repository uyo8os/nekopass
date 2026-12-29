<script setup lang="ts">
import {computed,toRefs,watch} from 'vue'
import TCPBrutalStatus from './TCPBrutalStatus.vue'
import type {Node} from './api'
import type {NodeProtocolsInput} from './node-protocol'
const props=defineProps<{form:NodeProtocolsInput;runtime?:Partial<Node>;nodes:{id:number;name:string;ingress_enabled:boolean}[];nodeID:number}>()
const {form:nodeForm,nodes,nodeID}=toRefs(props)
const reported=computed(()=>props.runtime??props.nodes.find(n=>n.id===props.nodeID))
const isTCP=computed(()=>['raw_tcp','h2'].includes(nodeForm.value.tunnel_transport))
const forwardingLimit = computed(() => {
 const {bandwidth_up_mbps:up = 0, bandwidth_down_mbps:down = 0} = nodeForm.value
 return up && down ? Math.min(up,down) : up || down || 0
})
defineEmits<{'edit-transport':[];'edit-security':[]}>()
const transportName=computed(()=>({raw_tcp:'raw(tcp)',h2:'h2',h3:'HTTP/3',raw_udp:'raw(udp)'}[nodeForm.value.tunnel_transport]||nodeForm.value.tunnel_transport))
watch(()=>nodeForm.value.tunnel_transport,transport=>{if(transport==='h3'){nodeForm.value.tunnel_security='tls';nodeForm.value.tls.fingerprint='off'};if(transport==='raw_udp')nodeForm.value.tls.fingerprint='off'},{immediate:true})
</script>
<template>
 <div data-testid="node-connection-fields">
  <div class="form-section-title">节点带宽（全局限速）</div>
  <div class="form-grid">
   <el-form-item label="上行带宽"><el-input-number v-model="nodeForm.bandwidth_up_mbps" :min="0" :max="1000000" :precision="0" data-testid="bandwidth-up"/><span class="field-tip">Mbps · 节点向外发送</span></el-form-item>
   <el-form-item label="下行带宽"><el-input-number v-model="nodeForm.bandwidth_down_mbps" :min="0" :max="1000000" :precision="0" data-testid="bandwidth-down"/><span class="field-tip">Mbps · 节点接收</span></el-form-item>
  </div>
  <p class="field-tip" data-testid="forwarding-limit" aria-live="polite">转发总上限 <strong>{{forwardingLimit ? forwardingLimit + ' Mbps' : '不限速'}}</strong>。本机节点的所有规则和连接共享，上传与下载合计。规则和套餐限速同时生效。</p>
  <p class="field-tip">每转发 1 MB，节点都要接收和发送各 1 MB。总上限取上下行中较小的非零值，0 表示该方向不限速。</p>
  <p class="field-tip">启用隧道 Brutal 时，入口和出口都需填写实际上下行带宽。入口和出口 TCP Brutal 共享本节点上行带宽。填得过高可能导致丢包和延迟。</p>
  <div class="form-section-title">入口配置</div>
  <el-form-item label="允许作为入口"><el-switch v-model="nodeForm.ingress_enabled"/></el-form-item>
  <el-form-item label="入口tcp Brutal">
   <el-switch v-model="nodeForm.client_tcp_brutal_enabled" data-testid="client-tcp-brutal-enabled"/>
   <span class="field-tip switch-hint">仅在你入口安装了tcp brutal的时候再打开，并且请确保上方带宽设置正确</span>
   <TCPBrutalStatus :node="reported"/>
  </el-form-item>
  <el-form-item label="UDP 入站规则">
   <el-checkbox v-model="nodeForm.deny_udp_ingress_creation" data-testid="deny-udp-ingress-creation">禁止用户在此节点创建 UDP 入站规则</el-checkbox>
   <span class="field-tip">限制新增及迁入的 UDP 规则；已有规则和 UDP 出口不受影响。</span>
  </el-form-item>
  <el-form-item v-if="nodeForm.ingress_enabled" label="允许用户选择直转">
   <el-switch v-model="nodeForm.allow_direct"/>
   <span class="field-tip switch-hint">关闭后，此入口的规则必须选择已关联的出口节点。</span>
  </el-form-item>
  <el-form-item label="入口流量倍率"><el-input v-model="nodeForm.ingress_multiplier" type="number" min="0" max="1000" step="0.0001" data-testid="ingress-multiplier"><template #append>倍</template></el-input></el-form-item>
  <slot name="ingress-actions"/>
  <div class="form-section-title">出口配置</div>
  <el-form-item label="作为出口节点">
   <el-switch v-model="nodeForm.tunnel_exit_enabled"/>
   <span class="field-tip switch-hint">关闭时仍可编辑并保存配置，启用出口后生效。</span>
  </el-form-item>
  <el-form-item label="出口 TCP Brutal">
   <el-switch v-model="nodeForm.exit_tcp_brutal_enabled" :disabled="!isTCP && !nodeForm.exit_tcp_brutal_enabled" data-testid="exit-tcp-brutal-enabled"/>
   <span class="field-tip switch-hint">{{isTCP?'仅加速出口发往入口的 TCP 隧道。需在出口安装 TCP Brutal v2，使用上方节点上行带宽。':'当前传输不使用 TCP，已保存的开关暂不生效。'}}</span>
   <TCPBrutalStatus :node="reported" exit/>
  </el-form-item>
  <el-form-item label="出口流量倍率"><el-input v-model="nodeForm.egress_multiplier" type="number" min="0" max="1000" step="0.0001" data-testid="egress-multiplier"><template #append>倍</template></el-input><span class="field-tip">消耗额度 = 实际流量 ×（入口倍率 + 所选出口倍率）。直转只计算入口倍率，合计 0 倍不消耗额度。</span></el-form-item>
  <div class="form-grid">
   <el-form-item label="隧道对外地址"><el-input v-model="nodeForm.tunnel_public_host" placeholder="入口节点可访问的域名或 IP"/></el-form-item>
   <el-form-item label="出口监听地址"><el-input v-model="nodeForm.tunnel_listen_host" placeholder="0.0.0.0"/></el-form-item>
   <el-form-item label="出口监听端口"><el-input-number v-model="nodeForm.tunnel_listen_port" :min="0" :max="65535"/><span class="field-tip">0 表示未配置；启用出口时须填写端口。</span></el-form-item>
   <el-form-item label="公网隧道端口">
    <el-input-number v-model="nodeForm.tls.public_port" :min="0" :max="65535"/>
    <span class="field-tip">0 使用监听端口；支持端口映射。</span>
   </el-form-item>
  </div>
  <el-form-item label="允许哪些入口使用此出口">
   <el-select v-model="nodeForm.allowed_ingress_ids" multiple filterable placeholder="选择入口节点">
    <el-option v-for="n in nodes.filter(n=>n.id!==nodeID&&n.ingress_enabled)" :key="n.id" :label="n.name" :value="n.id"/>
   </el-select>
   <span class="field-tip">用户还需要同时获得入口和出口所属节点组的套餐权限。</span>
  </el-form-item>
  <el-form-item label="传输协议">
   <div class="admin-actions">
    <el-tag data-testid="node-transport-summary">{{transportName}}</el-tag>
    <el-tag data-testid="node-security-summary" type="info">{{nodeForm.tunnel_security==='tls'?'TLS':nodeForm.tunnel_security==='random'?'全随机加密':'不加密'}}</el-tag>
    <el-button type="primary" plain @click="$emit('edit-transport')">编辑传输协议</el-button>
    <el-button plain @click="$emit('edit-security')">安全性设置</el-button>
   </div>
  </el-form-item>
 </div>
</template>
