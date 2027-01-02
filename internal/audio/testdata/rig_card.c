/* A capture-only sound card in user space, an ALSA ioplug plugin, for
 * TestMicStreamCountsWholePeriodsThroughTheRateConverter. It captures at the
 * wall clock's pace from its start, and its count moves with every frame
 * whenever ALSA asks for it: as a real card's count does once, when a program
 * reads the stream's status. Each frame holds the millisecond in which it was
 * captured. Its rate is the configuration's "rate" (32000 by default). */
#include <alsa/asoundlib.h>
#include <alsa/pcm_external.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/eventfd.h>
#include <time.h>

struct card {
	snd_pcm_ioplug_t io;
	long long start;
	int running;
};

static long long now(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec * 1000000000LL + t.tv_nsec;
}

static int card_start(snd_pcm_ioplug_t *io) {
	struct card *c = io->private_data;
	c->start = now();
	c->running = 1;
	return 0;
}

static int card_stop(snd_pcm_ioplug_t *io) {
	((struct card *)io->private_data)->running = 0;
	return 0;
}

/* The position in the buffer of the frames captured so far; an overrun stops
 * the card, as a card's driver does. */
static snd_pcm_sframes_t card_pointer(snd_pcm_ioplug_t *io) {
	struct card *c = io->private_data;
	if (!c->running) return 0;
	long long captured = (now() - c->start) * io->rate / 1000000000LL;
	if (captured - (long long)io->appl_ptr > (long long)io->buffer_size) {
		fprintf(stderr, "rig card: overrun\n");
		c->running = 0;
		return -EPIPE;
	}
	return captured % io->buffer_size;
}

static snd_pcm_sframes_t card_transfer(snd_pcm_ioplug_t *io, const snd_pcm_channel_area_t *a, snd_pcm_uframes_t off, snd_pcm_uframes_t n) {
	short *p = (short *)((char *)a->addr + (a->first + a->step * off) / 8);
	for (snd_pcm_uframes_t i = 0; i < n; i++) p[i] = (short)((io->appl_ptr + i) * 1000 / io->rate);
	return n;
}

static int card_hw_params(snd_pcm_ioplug_t *io, snd_pcm_hw_params_t *p) {
	(void)p;
	fprintf(stderr, "rig card: %u Hz, period %lu frames, buffer %lu frames\n", io->rate, io->period_size, io->buffer_size);
	return 0;
}

static int card_close(snd_pcm_ioplug_t *io) {
	free(io->private_data);
	return 0;
}

static const snd_pcm_ioplug_callback_t callbacks = {
	.start = card_start,
	.stop = card_stop,
	.pointer = card_pointer,
	.transfer = card_transfer,
	.hw_params = card_hw_params,
	.close = card_close,
};

SND_PCM_PLUGIN_DEFINE_FUNC(rigcard) {
	(void)root;
	long rate = 32000;
	snd_config_iterator_t i, next;
	snd_config_for_each(i, next, conf) {
		snd_config_t *n = snd_config_iterator_entry(i);
		const char *id;
		if (snd_config_get_id(n, &id) < 0) continue;
		if (!strcmp(id, "rate")) snd_config_get_integer(n, &rate);
	}
	if (stream != SND_PCM_STREAM_CAPTURE) return -EINVAL;
	struct card *c = calloc(1, sizeof *c);
	if (!c) return -ENOMEM;
	c->io.version = SND_PCM_IOPLUG_VERSION;
	c->io.name = "rigcard";
	c->io.callback = &callbacks;
	c->io.private_data = c;
	c->io.poll_fd = eventfd(1, EFD_NONBLOCK);
	c->io.poll_events = POLLIN;
	c->io.mmap_rw = 0;
	int err = snd_pcm_ioplug_create(&c->io, name, stream, mode);
	if (err < 0) {
		free(c);
		return err;
	}
	unsigned int access[] = {SND_PCM_ACCESS_MMAP_INTERLEAVED, SND_PCM_ACCESS_RW_INTERLEAVED};
	unsigned int format[] = {SND_PCM_FORMAT_S16};
	snd_pcm_ioplug_set_param_list(&c->io, SND_PCM_IOPLUG_HW_ACCESS, 2, access);
	snd_pcm_ioplug_set_param_list(&c->io, SND_PCM_IOPLUG_HW_FORMAT, 1, format);
	snd_pcm_ioplug_set_param_minmax(&c->io, SND_PCM_IOPLUG_HW_CHANNELS, 1, 1);
	snd_pcm_ioplug_set_param_minmax(&c->io, SND_PCM_IOPLUG_HW_RATE, rate, rate);
	snd_pcm_ioplug_set_param_minmax(&c->io, SND_PCM_IOPLUG_HW_PERIOD_BYTES, 64, 512 * 1024);
	snd_pcm_ioplug_set_param_minmax(&c->io, SND_PCM_IOPLUG_HW_BUFFER_BYTES, 128, 1024 * 1024);
	snd_pcm_ioplug_set_param_minmax(&c->io, SND_PCM_IOPLUG_HW_PERIODS, 2, 1024);
	*pcmp = c->io.pcm;
	return 0;
}
SND_PCM_PLUGIN_SYMBOL(rigcard);
