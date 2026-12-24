<script setup lang="ts">
import type { TLSMode, Transport, TransportKind } from '@sendplane/api'
import { computed, ref, watch } from 'vue'

import SpButton from '../components/SpButton.vue'
import SpCard from '../components/SpCard.vue'
import SpErrorNotice from '../components/SpErrorNotice.vue'
import SpField from '../components/SpField.vue'
import SpInput from '../components/SpInput.vue'
import SpPageHeader from '../components/SpPageHeader.vue'
import SpSelect from '../components/SpSelect.vue'
import SpSharedBadge from '../components/SpSharedBadge.vue'
import SpStatusBadge from '../components/SpStatusBadge.vue'
import SpTextarea from '../components/SpTextarea.vue'
import { useApiToast } from '../composables/useApiToast.js'
import { useAsync } from '../composables/useAsync.js'
import { useSendplane } from '../context.js'
import { formatDateTime, formatKeyValueLines, parseKeyValueLines } from '../lib/format.js'

const props = defineProps<{ transportId?: string }>()

const { client, t, locale, navigate } = useSendplane()
const toast = useApiToast()

const draft = ref({
  name: '',
  kind: 'smtp' as TransportKind,
  account_id: '',
  host: '',
  port: 587,
  tls: 'starttls' as TLSMode,
  username: '',
  password: '',
  max_conns: 4,
  rate_per_second: 0,
})
const domainRates = ref('')
const current = ref<Transport | undefined>()
const saving = ref(false)

const loaded = useAsync(
  (signal) =>
    props.transportId
      ? client.get('/api/v1/transports/{transportId}', {
          params: { path: { transportId: props.transportId } },
          signal,
        })
      : Promise.resolve(undefined as Transport | undefined),
  { watch: () => props.transportId },
)

watch(loaded.data, (transport) => {
  if (!transport) return
  current.value = transport
  draft.value = {
    name: transport.name,
    kind: transport.kind,
    account_id: transport.account_id ?? '',
    host: transport.host ?? '',
    port: transport.port ?? 587,
    tls: transport.tls ?? 'starttls',
    username: transport.username ?? '',
    // Never round-trips: the spec marks it writeOnly and answers with `has_password`.
    password: '',
    max_conns: transport.max_conns ?? 4,
    rate_per_second: transport.rate_per_second ?? 0,
  }
  domainRates.value = formatKeyValueLines(transport.domain_rate_per_second)
})

/**
 * A platform transport is resolved from the operator's config file and has no
 * stored row to write to (`403 platform_read_only`), so this screen becomes a
 * read-only view of its settings and circuit state.
 */
const shared = computed(() => current.value?.shared === true)

const tlsOptions = computed(() =>
  (['none', 'starttls', 'tls'] as const).map((mode) => ({ value: mode, label: mode })),
)

const isCloudflare = computed(() => draft.value.kind === 'cloudflare')

const kindOptions = computed(() =>
  (['smtp', 'cloudflare'] as const).map((kind) => ({
    value: kind,
    label: t(`transport.kinds.${kind}`),
  })),
)

/** A credential typed for one kind must never be submitted as the other's. */
function setKind(kind: string) {
  draft.value.kind = kind as TransportKind
  draft.value.password = ''
}

const canSave = computed(() => {
  if (!draft.value.name) return false
  if (!isCloudflare.value) return Boolean(draft.value.host)
  // On update an omitted token keeps the stored one.
  return Boolean(draft.value.account_id && (props.transportId || draft.value.password))
})

/** Only the selected kind's fields: the API answers 422 to the other kind's. */
function connectionFields() {
  // `smtp` is the API's default kind, so only `cloudflare` has to name itself.
  if (isCloudflare.value) {
    return { kind: 'cloudflare' as const, account_id: draft.value.account_id }
  }
  return {
    host: draft.value.host,
    port: Number(draft.value.port),
    tls: draft.value.tls,
    username: draft.value.username,
  }
}

function body() {
  const rates = parseKeyValueLines(domainRates.value)
  return {
    name: draft.value.name,
    ...connectionFields(),
    max_conns: Number(draft.value.max_conns),
    rate_per_second: Number(draft.value.rate_per_second),
    ...(Object.keys(rates).length ? { domain_rate_per_second: rates } : {}),
    ...(draft.value.password ? { password: draft.value.password } : {}),
  }
}

async function save() {
  saving.value = true
  try {
    if (props.transportId && current.value?.version !== undefined) {
      await client.put('/api/v1/transports/{transportId}', {
        params: { path: { transportId: props.transportId } },
        body: { ...body(), version: current.value.version },
      })
      await loaded.reload()
    } else {
      const created = await client.post('/api/v1/transports', { body: body() })
      if (created.id) navigate({ name: 'transport', params: { transportId: created.id } })
    }
    toast.success(t('common.saved'))
  } catch (error) {
    toast.fail(error)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="sp-page">
    <SpPageHeader :title="transportId ? draft.name || t('transport.one') : t('transport.new')">
      <template #breadcrumb>
        <a class="sp-link" href="#" @click.prevent="navigate({ name: 'transports' })">
          ← {{ t('transport.title') }}
        </a>
      </template>
      <template #badge>
        <SpSharedBadge v-if="shared" />
        <SpStatusBadge
          v-if="current?.status"
          kind="transport"
          :value="current.status"
          :title="current.status_reason"
        />
      </template>
      <template #actions>
        <SpButton
          v-if="!shared"
          variant="primary"
          :loading="saving"
          :disabled="!canSave"
          @click="save"
        >
          {{ t('common.save') }}
        </SpButton>
      </template>
    </SpPageHeader>

    <SpErrorNotice
      :error="loaded.error.value"
      :on-retry="() => loaded.reload()"
      class="sp-page__block"
    />

    <SpCard v-if="shared" class="sp-page__block">
      <p class="sp-note">{{ t('shared.readOnly') }}</p>
      <dl class="sp-detail-list">
        <dt>{{ t('common.name') }}</dt>
        <dd>{{ current?.name }}</dd>
        <dt>{{ t('transport.kind') }}</dt>
        <dd>{{ t(`transport.kinds.${draft.kind}`) }}</dd>
        <template v-if="isCloudflare">
          <dt>{{ t('transport.accountId') }}</dt>
          <dd class="sp-mono">{{ current?.account_id || '—' }}</dd>
        </template>
        <template v-else>
          <dt>{{ t('transport.host') }}</dt>
          <dd class="sp-mono">{{ current?.host }}:{{ current?.port }}</dd>
          <dt>{{ t('transport.tls') }}</dt>
          <dd>{{ current?.tls ?? '—' }}</dd>
          <dt>{{ t('transport.username') }}</dt>
          <dd class="sp-mono">{{ current?.username || '—' }}</dd>
        </template>
        <dt>{{ t(isCloudflare ? 'transport.concurrentRequests' : 'transport.maxConns') }}</dt>
        <dd>{{ current?.max_conns ?? '—' }}</dd>
        <dt>{{ t('transport.ratePerSecond') }}</dt>
        <dd>{{ current?.rate_per_second ?? '—' }}</dd>
      </dl>
    </SpCard>

    <SpCard v-else class="sp-page__block">
      <p v-if="isCloudflare" class="sp-note">{{ t('transport.cloudflareNote') }}</p>
      <form class="sp-form-grid" @submit.prevent="save">
        <SpField v-slot="{ id }" :label="t('transport.kind')">
          <SpSelect
            :id="id"
            :model-value="draft.kind"
            :options="kindOptions"
            :disabled="Boolean(transportId)"
            @update:model-value="setKind"
          />
        </SpField>
        <SpField v-slot="{ id }" :label="t('common.name')" required>
          <SpInput :id="id" v-model="draft.name" />
        </SpField>
        <template v-if="isCloudflare">
          <SpField
            v-slot="{ id, describedBy }"
            :label="t('transport.accountId')"
            :hint="t('transport.accountIdHint')"
            required
          >
            <SpInput
              :id="id"
              v-model="draft.account_id"
              autocomplete="off"
              :described-by="describedBy"
            />
          </SpField>
          <SpField
            v-slot="{ id, describedBy }"
            :label="t('transport.apiToken')"
            :hint="current?.has_password ? t('transport.apiTokenSet') : t('transport.apiTokenHint')"
            :required="!transportId"
          >
            <SpInput
              :id="id"
              v-model="draft.password"
              type="password"
              autocomplete="new-password"
              :described-by="describedBy"
            />
          </SpField>
        </template>
        <template v-else>
          <SpField v-slot="{ id }" :label="t('transport.host')" required>
            <SpInput :id="id" v-model="draft.host" />
          </SpField>
          <SpField v-slot="{ id }" :label="t('transport.port')" required>
            <SpInput :id="id" v-model="draft.port" type="number" :min="1" :max="65535" />
          </SpField>
          <SpField v-slot="{ id }" :label="t('transport.tls')">
            <SpSelect :id="id" v-model="draft.tls" :options="tlsOptions" />
          </SpField>
          <SpField v-slot="{ id }" :label="t('transport.username')">
            <SpInput :id="id" v-model="draft.username" autocomplete="off" />
          </SpField>
          <SpField
            v-slot="{ id, describedBy }"
            :label="t('transport.password')"
            :hint="current?.has_password ? t('transport.passwordSet') : undefined"
          >
            <SpInput
              :id="id"
              v-model="draft.password"
              type="password"
              autocomplete="new-password"
              :described-by="describedBy"
            />
          </SpField>
        </template>
        <SpField
          v-slot="{ id }"
          :label="t(isCloudflare ? 'transport.concurrentRequests' : 'transport.maxConns')"
        >
          <SpInput :id="id" v-model="draft.max_conns" type="number" :min="1" />
        </SpField>
        <SpField
          v-slot="{ id, describedBy }"
          :label="t('transport.ratePerSecond')"
          :hint="t('transport.rateHint')"
        >
          <SpInput
            :id="id"
            v-model="draft.rate_per_second"
            type="number"
            :min="0"
            :step="0.1"
            :described-by="describedBy"
          />
        </SpField>
      </form>
    </SpCard>

    <SpCard v-if="!shared" :title="t('transport.domainRates')" class="sp-page__block">
      <SpField
        v-slot="{ id, describedBy }"
        :label="t('transport.domainRates')"
        :hint="t('transport.domainRatesHint')"
      >
        <SpTextarea :id="id" v-model="domainRates" mono :rows="5" :described-by="describedBy" />
      </SpField>
    </SpCard>

    <SpCard v-if="current" :title="t('transport.health')">
      <dl class="sp-detail-list">
        <dt>{{ t('common.status') }}</dt>
        <dd><SpStatusBadge kind="transport" :value="current.status" /></dd>
        <dt>{{ t('transport.statusReason') }}</dt>
        <dd>{{ current.status_reason || '—' }}</dd>
        <dt>{{ t('transport.statusChangedAt') }}</dt>
        <dd>{{ formatDateTime(current.status_changed_at, locale) }}</dd>
      </dl>
    </SpCard>
  </div>
</template>
